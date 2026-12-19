package policy

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"drkr.io/sorana/internal/provider/perr"
	"drkr.io/sorana/internal/provider/stt"
	"drkr.io/sorana/provider"
)

// rtEvent is one client event a fake Realtime server received.
type rtEvent struct {
	conn    int
	typ     string
	samples int // 24 kHz samples appended
}

// rtConn is one accepted connection of the fake server.
type rtConn struct {
	n  int
	ws *websocket.Conn
	// items counts the commits answered on this connection.
	items int
}

func (c *rtConn) send(format string, args ...any) {
	_ = c.ws.Write(context.Background(), websocket.MessageText, fmt.Appendf(nil, format, args...))
}

// rtServer is a fake OpenAI Realtime transcription server. accept
// answers handshake n with a status, 0 to upgrade; on runs for each
// client event after it is recorded.
type rtServer struct {
	t      *testing.T
	url    string
	events chan rtEvent
	mu     sync.Mutex
	dials  int
	accept func(n int, w http.ResponseWriter, r *http.Request) int
	on     func(c *rtConn, e rtEvent)
}

func newRTServer(t *testing.T, on func(c *rtConn, e rtEvent)) *rtServer {
	s := &rtServer{t: t, events: make(chan rtEvent, 256), on: on}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		n := s.dials
		s.dials++
		accept := s.accept
		s.mu.Unlock()
		if accept != nil {
			if code := accept(n, w, r); code != 0 {
				w.WriteHeader(code)
				return
			}
		}
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		ws.SetReadLimit(1 << 22)
		c := &rtConn{n: n, ws: ws}
		for {
			_, b, err := ws.Read(context.Background())
			if err != nil {
				return
			}
			var m struct {
				Type  string `json:"type"`
				Audio string `json:"audio"`
			}
			if json.Unmarshal(b, &m) != nil {
				t.Errorf("malformed client event %q", b)
				return
			}
			pcm, _ := base64.StdEncoding.DecodeString(m.Audio)
			e := rtEvent{conn: n, typ: m.Type, samples: len(pcm) / 2}
			s.events <- e
			if s.on != nil {
				s.on(c, e)
			}
		}
	}))
	t.Cleanup(srv.Close)
	s.url = "ws" + strings.TrimPrefix(srv.URL, "http")
	return s
}

func (s *rtServer) dialCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dials
}

func (s *rtServer) entry(name string, partials bool) ASREntry {
	a, err := stt.NewRealtime(stt.RealtimeOptions{URL: s.url, Model: "m", Partials: partials})
	if err != nil {
		s.t.Fatal(err)
	}
	return ASREntry{Entry: Entry{Name: name}, Stream: a}
}

// within returns the next client event that is not session.update, if
// one arrives within d.
func (s *rtServer) within(d time.Duration) (rtEvent, bool) {
	timeout := time.After(d)
	for {
		select {
		case e := <-s.events:
			if e.typ != "session.update" {
				return e, true
			}
		case <-timeout:
			return rtEvent{}, false
		}
	}
}

// armed waits until a timer is due d from now: the worker has armed it.
func (c *manualClock) armed(t *testing.T, d time.Duration) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		c.mu.Lock()
		at := c.now.Add(d)
		for _, tm := range c.timers {
			if tm.live && tm.at.Equal(at) {
				c.mu.Unlock()
				return
			}
		}
		c.mu.Unlock()
		if time.Now().After(deadline) {
			t.Fatalf("no timer armed %s from now", d)
		}
		time.Sleep(time.Millisecond)
	}
}

// next returns the next client event that is not session.update.
func (s *rtServer) next() rtEvent {
	s.t.Helper()
	for {
		select {
		case e := <-s.events:
			if e.typ != "session.update" {
				return e
			}
		case <-time.After(5 * time.Second):
			s.t.Fatal("no client event")
		}
	}
}

// answer commits on each commit and completes it with texts in order.
func answer(texts ...string) func(c *rtConn, e rtEvent) {
	var mu sync.Mutex
	k := 0
	return func(c *rtConn, e rtEvent) {
		if e.typ != "input_audio_buffer.commit" {
			return
		}
		mu.Lock()
		text := texts[min(k, len(texts)-1)]
		k++
		mu.Unlock()
		id := fmt.Sprintf("item_%d_%d", c.n, c.items)
		c.items++
		c.send(`{"type":"input_audio_buffer.committed","item_id":%q}`, id)
		c.send(`{"type":"conversation.item.input_audio_transcription.completed","item_id":%q,"transcript":%q}`, id, text)
	}
}

// streamFixture is a streaming ASR policy on a manual clock.
type streamFixture struct {
	*asrFixture
	got chan provider.Transcript
	st  provider.TranscribeStream
}

func newStreamFixture(t *testing.T, o StreamOptions, entries ...ASREntry) *streamFixture {
	f := &streamFixture{asrFixture: &asrFixture{clk: newClock(), health: &healthLog{}, meter: &meter{}}, got: make(chan provider.Transcript, 16)}
	a, err := NewASR(ASROptions{
		Entries: entries, Clock: f.clk, Meter: f.meter, Stream: o,
		Monitor: NewMonitor(f.clk, time.Minute, f.health.add),
	})
	if err != nil {
		t.Fatal(err)
	}
	f.asr = a
	tr := a.ForSession("s1")
	if p, ok := tr.(provider.PartialTranscriber); !ok || p.Partials() != entries[0].Stream.Partials() {
		t.Fatalf("streaming Transcriber %T does not report its partials", tr)
	}
	f.st, err = tr.Open(context.Background(), func(tr provider.Transcript) { f.got <- tr })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.st.Close() })
	return f
}

func (f *streamFixture) next(t *testing.T) provider.Transcript {
	t.Helper()
	select {
	case tr := <-f.got:
		return tr
	case <-time.After(5 * time.Second):
		t.Fatal("no transcript")
	}
	return provider.Transcript{}
}

// ms is d of 16 kHz audio.
func ms(d int) []int16 { return make([]int16, d*16) }

func TestStreamDialsOnSpeechAndTranscribes(t *testing.T) {
	srv := newRTServer(t, answer("hello there"))
	f := newStreamFixture(t, StreamOptions{}, srv.entry("rt", true))
	if err := f.st.Commit(0); err != nil {
		t.Fatal(err)
	}
	if tr := f.next(t); tr.Segment != 0 || tr.Text != "" || tr.Err != nil {
		t.Fatalf("empty segment: %+v", tr)
	}
	if srv.dialCount() != 0 {
		t.Fatal("dialled without speech")
	}
	_ = f.st.Write(ms(500))
	_ = f.st.Write(ms(500))
	_ = f.st.Commit(1)
	tr := f.next(t)
	if tr.Segment != 1 || tr.Text != "hello there" || tr.Err != nil || tr.Audio != time.Second {
		t.Fatalf("segment 1: %+v", tr)
	}
	ev := f.meter.recorded()
	if len(ev) != 1 || ev[0].Audio != time.Second || ev[0].Duplicate != 0 || ev[0].Retry || ev[0].Err != nil || ev[0].Provider != "rt" {
		t.Fatalf("events %+v", ev)
	}
}

func TestStreamPreRollRecordsDuplicates(t *testing.T) {
	srv := newRTServer(t, answer("one", "two"))
	f := newStreamFixture(t, StreamOptions{}, srv.entry("rt", false))
	p, ok := f.st.(provider.PreRollStream)
	if !ok || p.PreRoll() != DefaultPreRoll {
		t.Fatalf("stream %T takes no pre-roll", f.st)
	}
	_ = f.st.Write(ms(1000))
	_ = f.st.Commit(0)
	f.next(t)
	// 300 ms of pre-roll, of which the first 100 ms ended segment 0.
	_ = p.WritePreRoll(ms(300), 100*16)
	_ = f.st.Write(ms(700))
	_ = f.st.Commit(1)
	if tr := f.next(t); tr.Text != "two" || tr.Audio != time.Second {
		t.Fatalf("segment 1: %+v", tr)
	}
	ev := f.meter.recorded()
	if len(ev) != 2 || ev[1].Audio != time.Second || ev[1].Duplicate != 100*time.Millisecond {
		t.Fatalf("events %+v: want the pre-roll overlap as duplicate", ev)
	}
}

func TestStreamPartials(t *testing.T) {
	srv := newRTServer(t, func(c *rtConn, e rtEvent) {
		switch e.typ {
		case "input_audio_buffer.append":
			c.send(`{"type":"conversation.item.input_audio_transcription.delta","item_id":"a","delta":"word "}`)
		case "input_audio_buffer.commit":
			c.send(`{"type":"input_audio_buffer.committed","item_id":"a"}`)
			c.send(`{"type":"conversation.item.input_audio_transcription.completed","item_id":"a","transcript":"word word"}`)
		}
	})
	f := newStreamFixture(t, StreamOptions{}, srv.entry("rt", true))
	_ = f.st.Write(ms(200))
	if tr := f.next(t); !tr.Partial || tr.Text != "word" {
		t.Fatalf("first partial %+v", tr)
	}
	srv.next()
	_ = f.st.Write(ms(200))
	if tr := f.next(t); !tr.Partial || tr.Text != "word word" {
		t.Fatalf("second partial %+v", tr)
	}
	_ = f.st.Commit(0)
	if tr := f.next(t); tr.Partial || tr.Text != "word word" || tr.Segment != 0 {
		t.Fatalf("final %+v", tr)
	}
}

func TestStreamIdleClose(t *testing.T) {
	srv := newRTServer(t, answer("a", "b"))
	f := newStreamFixture(t, StreamOptions{IdleTimeout: 10 * time.Second}, srv.entry("rt", false))
	_ = f.st.Write(ms(500))
	_ = f.st.Commit(0)
	f.next(t)
	f.clk.armed(t, 10*time.Second)
	f.clk.advance(9 * time.Second)
	_ = f.st.Write(ms(500))
	_ = f.st.Commit(1)
	f.next(t)
	if n := srv.dialCount(); n != 1 {
		t.Fatalf("%d connections before the idle timeout, want 1", n)
	}
	f.clk.armed(t, 10*time.Second)
	f.clk.advance(10 * time.Second)
	_ = f.st.Write(ms(500))
	_ = f.st.Commit(2)
	if tr := f.next(t); tr.Text != "b" || tr.Err != nil {
		t.Fatalf("after idle close: %+v", tr)
	}
	if n := srv.dialCount(); n != 2 {
		t.Fatalf("%d connections, want a new one after the idle close", n)
	}
	for _, e := range f.meter.recorded() {
		if e.Retry || e.Err != nil {
			t.Fatalf("idle close recorded %+v", e)
		}
	}
}

func TestStreamRedialsOnceWithoutResending(t *testing.T) {
	var mu sync.Mutex
	dropped := false
	srv := newRTServer(t, nil)
	srv.on = func(c *rtConn, e rtEvent) {
		mu.Lock()
		drop := !dropped && e.typ == "input_audio_buffer.append"
		dropped = dropped || drop
		mu.Unlock()
		if drop {
			_ = c.ws.CloseNow()
			return
		}
		answer("rest")(c, e)
	}
	f := newStreamFixture(t, StreamOptions{}, srv.entry("rt", false))
	_ = f.st.Write(ms(400))
	if e := srv.next(); e.conn != 0 || e.samples != 400*24 {
		t.Fatalf("first append %+v", e)
	}
	// Wait for the drop to be noticed: the next audio goes out on a new
	// connection.
	deadline := time.Now().Add(5 * time.Second)
	for {
		_ = f.st.Write(ms(20))
		if e, ok := srv.within(50 * time.Millisecond); ok && e.conn == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no redial")
		}
	}
	// The new connection needs 100 ms before it takes a commit.
	_ = f.st.Write(ms(200))
	_ = f.st.Commit(0)
	e := srv.next()
	for e.typ == "input_audio_buffer.append" {
		e = srv.next()
	}
	if e.typ != "input_audio_buffer.commit" || e.conn != 1 {
		t.Fatalf("commit %+v", e)
	}
	tr := f.next(t)
	if tr.Text != "rest" || !perr.IsClass(tr.Err, perr.Transient) {
		t.Fatalf("transcript %+v: want the text after the drop and the loss as its error", tr)
	}
	if n := srv.dialCount(); n != 2 {
		t.Fatalf("%d connections, want 2", n)
	}
	retries := 0
	for _, e := range f.meter.recorded() {
		if e.Retry {
			retries++
			if e.Audio != 0 || e.Err != nil {
				t.Fatalf("retry event %+v re-sent audio", e)
			}
		}
	}
	if retries != 1 {
		t.Fatalf("%d retries recorded, want 1", retries)
	}
}

func TestStreamHandshakeFailures(t *testing.T) {
	for _, tc := range []struct {
		name    string
		codes   []int
		class   perr.Class
		dials   int
		healthy bool
	}{
		{"429 cools down", []int{429}, perr.RateLimited, 1, false},
		{"401 rejected", []int{401}, perr.Rejected, 1, true},
		{"503 retried once", []int{503, 503}, perr.Transient, 2, true},
		{"503 then ok", []int{503, 0}, 0, 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newRTServer(t, answer("ok"))
			srv.accept = func(n int, _ http.ResponseWriter, _ *http.Request) int {
				return tc.codes[min(n, len(tc.codes)-1)]
			}
			f := newStreamFixture(t, StreamOptions{}, srv.entry("rt", false))
			_ = f.st.Write(ms(500))
			_ = f.st.Commit(0)
			tr := f.next(t)
			if tc.class == 0 {
				if tr.Err != nil || tr.Text != "ok" {
					t.Fatalf("transcript %+v", tr)
				}
			} else if !perr.IsClass(tr.Err, tc.class) {
				t.Fatalf("transcript %+v: want %s", tr, tc.class)
			}
			if n := srv.dialCount(); n != tc.dials {
				t.Fatalf("%d dials, want %d", n, tc.dials)
			}
			if exhausted := f.asr.o.Monitor.Exhausted(perr.ASR, "rt"); exhausted == tc.healthy {
				t.Fatalf("exhausted %v", exhausted)
			}
		})
	}
}

func TestStreamConnectTimeout(t *testing.T) {
	release := make(chan struct{})
	srv := newRTServer(t, answer("late"))
	reached := make(chan struct{}, 1)
	srv.accept = func(int, http.ResponseWriter, *http.Request) int {
		reached <- struct{}{}
		<-release
		return 503
	}
	defer close(release)
	f := newStreamFixture(t, StreamOptions{}, srv.entry("rt", false))
	_ = f.st.Write(ms(500))
	<-reached
	f.clk.advance(Connect)
	_ = f.st.Commit(0)
	if tr := f.next(t); !perr.IsClass(tr.Err, perr.Timeout) {
		t.Fatalf("transcript %+v: want a timeout", tr)
	}
}

func TestStreamResultDeadline(t *testing.T) {
	srv := newRTServer(t, nil) // never answers
	f := newStreamFixture(t, StreamOptions{}, srv.entry("rt", false))
	_ = f.st.Write(ms(1000))
	_ = f.st.Commit(0)
	f.clk.armed(t, BatchDeadline(time.Second))
	f.clk.advance(BatchDeadline(time.Second) - time.Millisecond)
	select {
	case tr := <-f.got:
		t.Fatalf("early %+v", tr)
	default:
	}
	f.clk.advance(time.Millisecond)
	if tr := f.next(t); tr.Segment != 0 || !perr.IsClass(tr.Err, perr.Timeout) || tr.Audio != time.Second {
		t.Fatalf("transcript %+v: want a timeout", tr)
	}
}

func TestStreamBudgetSpent(t *testing.T) {
	srv := newRTServer(t, answer("x"))
	f := newStreamFixture(t, StreamOptions{}, srv.entry("rt", false))
	f.meter.mu.Lock()
	f.meter.spent = true
	f.meter.mu.Unlock()
	_ = f.st.Write(ms(500))
	_ = f.st.Commit(0)
	if tr := f.next(t); !perr.IsClass(tr.Err, perr.Exhausted) {
		t.Fatalf("transcript %+v", tr)
	}
	if srv.dialCount() != 0 || len(f.meter.recorded()) != 0 {
		t.Fatal("a spent budget still dialled or recorded")
	}
}
