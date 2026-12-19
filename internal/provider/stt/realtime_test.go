package stt

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"drkr.io/sorana/internal/provider/perr"
	"drkr.io/sorana/internal/provider/transcribe"
)

// peer is the server side of one fake Realtime connection.
type peer struct {
	t    *testing.T
	ws   *websocket.Conn
	r    *http.Request
	recv chan map[string]any
}

// next returns the next client event.
func (p *peer) next() map[string]any {
	p.t.Helper()
	select {
	case m, ok := <-p.recv:
		if !ok {
			p.t.Fatal("connection closed")
		}
		return m
	case <-time.After(5 * time.Second):
		p.t.Fatal("no client event")
	}
	return nil
}

// expect returns the next client event, which must be of type typ.
func (p *peer) expect(typ string) map[string]any {
	p.t.Helper()
	m := p.next()
	if m["type"] != typ {
		p.t.Fatalf("client sent %v, want %s", m["type"], typ)
	}
	return m
}

func (p *peer) send(format string, args ...any) {
	if err := p.ws.Write(context.Background(), websocket.MessageText, fmt.Appendf(nil, format, args...)); err != nil {
		p.t.Errorf("send: %v", err)
	}
}

// newRealtimeServer serves fake Realtime connections, each handed to the
// test on the returned channel after its session.update.
func newRealtimeServer(t *testing.T) (string, chan *peer) {
	peers := make(chan *peer, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		ws.SetReadLimit(1 << 22)
		p := &peer{t: t, ws: ws, r: r, recv: make(chan map[string]any, 64)}
		peers <- p
		defer close(p.recv)
		for {
			_, b, err := ws.Read(context.Background())
			if err != nil {
				return
			}
			var m map[string]any
			if err := json.Unmarshal(b, &m); err != nil {
				t.Errorf("malformed client event %q", b)
				return
			}
			p.recv <- m
		}
	}))
	t.Cleanup(srv.Close)
	return "ws" + strings.TrimPrefix(srv.URL, "http"), peers
}

// results collects a connection's results.
type results chan transcribe.StreamResult

func (r results) next(t *testing.T) transcribe.StreamResult {
	t.Helper()
	select {
	case x := <-r:
		return x
	case <-time.After(5 * time.Second):
		t.Fatal("no result")
	}
	return transcribe.StreamResult{}
}

func dialRealtime(t *testing.T, o RealtimeOptions) (transcribe.StreamConn, results) {
	t.Helper()
	a, err := NewRealtime(o)
	if err != nil {
		t.Fatal(err)
	}
	got := make(results, 64)
	c, err := a.Dial(context.Background(), func(r transcribe.StreamResult) { got <- r })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c, got
}

// tone is d of a 16 kHz ramp, so resampled audio is not all zeros.
func tone(d time.Duration) []int16 {
	pcm := make([]int16, int(d/time.Millisecond)*16)
	for i := range pcm {
		pcm[i] = int16(i % 1000 * 20)
	}
	return pcm
}

func TestRealtimeSessionAndAudio(t *testing.T) {
	url, peers := newRealtimeServer(t)
	c, got := dialRealtime(t, RealtimeOptions{URL: url + "/v1/realtime", Model: "gpt-live-transcribe", Language: "nl", APIKey: "k"})
	p := <-peers
	if a := p.r.Header.Get("Authorization"); a != "Bearer k" {
		t.Fatalf("authorization %q", a)
	}
	if q := p.r.URL.Query(); q.Get("intent") != "transcription" || q.Has("model") {
		t.Fatalf("query %v", q)
	}
	u := p.expect("session.update")
	b, _ := json.Marshal(u["session"])
	want := `{"audio":{"input":{"format":{"rate":24000,"type":"audio/pcm"},"transcription":{"language":"nl","model":"gpt-live-transcribe"},"turn_detection":null}},"type":"transcription"}`
	if string(b) != want {
		t.Fatalf("session.update\n got %s\nwant %s", b, want)
	}

	if err := c.Append(tone(200 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	m := p.expect("input_audio_buffer.append")
	raw, err := base64.StdEncoding.DecodeString(m["audio"].(string))
	if err != nil || len(raw) != 2*4800 {
		t.Fatalf("appended %d bytes, %v: want 200 ms at 24 kHz", len(raw), err)
	}
	nonzero := false
	for i := 0; i < len(raw); i += 2 {
		nonzero = nonzero || binary.LittleEndian.Uint16(raw[i:]) != 0
	}
	if !nonzero {
		t.Fatal("appended silence")
	}
	if err := c.Commit(); err != nil {
		t.Fatal(err)
	}
	p.expect("input_audio_buffer.commit")
	p.send(`{"type":"input_audio_buffer.committed","item_id":"i0"}`)
	p.send(`{"type":"conversation.item.input_audio_transcription.completed","item_id":"i0","transcript":" Hallo. "}`)
	if r := got.next(t); r.Commit != 0 || r.Text != "Hallo." || r.Partial || r.Err != nil {
		t.Fatalf("result %+v", r)
	}
}

func TestRealtimePartialsAndOutOfOrderCompletion(t *testing.T) {
	url, peers := newRealtimeServer(t)
	c, got := dialRealtime(t, RealtimeOptions{URL: url, Partials: true})
	p := <-peers
	p.expect("session.update")
	_ = c.Append(tone(200 * time.Millisecond))
	p.expect("input_audio_buffer.append")
	// Deltas may come before the commit is acknowledged.
	p.send(`{"type":"conversation.item.input_audio_transcription.delta","item_id":"i0","delta":"one"}`)
	p.send(`{"type":"conversation.item.input_audio_transcription.delta","item_id":"i0","delta":" two"}`)
	if r := got.next(t); !r.Partial || r.Text != "one" {
		t.Fatalf("partial %+v", r)
	}
	if r := got.next(t); !r.Partial || r.Text != "one two" {
		t.Fatalf("partial %+v", r)
	}
	_ = c.Commit()
	p.expect("input_audio_buffer.commit")
	p.send(`{"type":"input_audio_buffer.committed","item_id":"i0"}`)
	_ = c.Append(tone(200 * time.Millisecond))
	p.expect("input_audio_buffer.append")
	_ = c.Commit()
	p.expect("input_audio_buffer.commit")
	p.send(`{"type":"input_audio_buffer.committed","item_id":"i1","previous_item_id":"i0"}`)
	p.send(`{"type":"conversation.item.input_audio_transcription.completed","item_id":"i1","transcript":"three"}`)
	if r := got.next(t); r.Commit != 1 || r.Text != "three" {
		t.Fatalf("second commit first: %+v", r)
	}
	// A late delta of a committed item is no partial of the open segment.
	p.send(`{"type":"conversation.item.input_audio_transcription.delta","item_id":"i0","delta":" late"}`)
	p.send(`{"type":"conversation.item.input_audio_transcription.completed","item_id":"i0","transcript":"one two"}`)
	if r := got.next(t); r.Commit != 0 || r.Text != "one two" || r.Partial {
		t.Fatalf("first commit: %+v", r)
	}
}

func TestRealtimeServerCommitsJoinTheSegment(t *testing.T) {
	url, peers := newRealtimeServer(t)
	c, got := dialRealtime(t, RealtimeOptions{URL: url})
	p := <-peers
	p.expect("session.update")
	_ = c.Append(tone(400 * time.Millisecond))
	p.expect("input_audio_buffer.append")
	// The server's own VAD commits mid-segment.
	p.send(`{"type":"input_audio_buffer.committed","item_id":"a"}`)
	p.send(`{"type":"conversation.item.input_audio_transcription.completed","item_id":"a","transcript":"first half"}`)
	_ = c.Append(tone(200 * time.Millisecond))
	p.expect("input_audio_buffer.append")
	_ = c.Commit()
	p.expect("input_audio_buffer.commit")
	p.send(`{"type":"input_audio_buffer.committed","item_id":"b"}`)
	select {
	case r := <-got:
		t.Fatalf("result %+v before every item completed", r)
	case <-time.After(20 * time.Millisecond):
	}
	p.send(`{"type":"conversation.item.input_audio_transcription.completed","item_id":"b","transcript":"second half"}`)
	if r := got.next(t); r.Commit != 0 || r.Text != "first half second half" {
		t.Fatalf("result %+v", r)
	}

	// The server committed everything: the commit finds the buffer empty.
	_ = c.Append(tone(400 * time.Millisecond))
	p.expect("input_audio_buffer.append")
	p.send(`{"type":"input_audio_buffer.committed","item_id":"c"}`)
	_ = c.Commit()
	p.expect("input_audio_buffer.commit")
	p.send(`{"type":"error","error":{"type":"invalid_request_error","code":"input_audio_buffer_commit_empty","message":"buffer too small"}}`)
	p.send(`{"type":"conversation.item.input_audio_transcription.completed","item_id":"c","transcript":"all of it"}`)
	if r := got.next(t); r.Commit != 1 || r.Text != "all of it" || r.Err != nil {
		t.Fatalf("result %+v", r)
	}
}

func TestRealtimeShortSegmentIsCleared(t *testing.T) {
	url, peers := newRealtimeServer(t)
	c, got := dialRealtime(t, RealtimeOptions{URL: url, Partials: true})
	p := <-peers
	p.expect("session.update")
	_ = c.Append(tone(60 * time.Millisecond))
	p.expect("input_audio_buffer.append")
	_ = c.Commit()
	p.expect("input_audio_buffer.clear")
	if r := got.next(t); r.Commit != 0 || r.Text != "" || r.Err != nil {
		t.Fatalf("result %+v", r)
	}
	// The count restarts: the next segment commits.
	_ = c.Append(tone(100 * time.Millisecond))
	p.expect("input_audio_buffer.append")
	_ = c.Commit()
	p.expect("input_audio_buffer.commit")
}

func TestRealtimeErrors(t *testing.T) {
	for _, tc := range []struct {
		event string
		class perr.Class
		code  string
	}{
		{`{"type":"error","error":{"type":"server_error","code":null,"message":"secret detail"}}`, perr.Transient, "server_error"},
		{`{"type":"error","error":{"type":"insufficient_quota","code":"insufficient_quota","message":"secret detail"}}`, perr.RateLimited, "insufficient_quota"},
		{`{"type":"error","error":{"type":"invalid_request_error","code":"invalid_value","message":"secret detail"}}`, perr.Rejected, "invalid_value"},
		{`not json`, perr.Protocol, ""},
	} {
		t.Run(tc.code, func(t *testing.T) {
			url, peers := newRealtimeServer(t)
			_, got := dialRealtime(t, RealtimeOptions{URL: url})
			p := <-peers
			p.expect("session.update")
			p.send("%s", tc.event)
			r := got.next(t)
			var e *perr.Error
			if !r.Closed || !perr.IsClass(r.Err, tc.class) || !asPerr(r.Err, &e) || e.Code != tc.code {
				t.Fatalf("result %+v: want closed with %s %q", r, tc.class, tc.code)
			}
			if strings.Contains(r.Err.Error(), "secret") {
				t.Fatalf("error %q carries provider text", r.Err)
			}
		})
	}
}

func asPerr(err error, e **perr.Error) bool {
	pe, ok := err.(*perr.Error)
	*e = pe
	return ok
}

func TestRealtimeFailedItem(t *testing.T) {
	url, peers := newRealtimeServer(t)
	c, got := dialRealtime(t, RealtimeOptions{URL: url})
	p := <-peers
	p.expect("session.update")
	_ = c.Append(tone(200 * time.Millisecond))
	_ = c.Commit()
	p.send(`{"type":"input_audio_buffer.committed","item_id":"i0"}`)
	p.send(`{"type":"conversation.item.input_audio_transcription.failed","item_id":"i0","error":{"type":"transcription_error","code":"audio_unintelligible"}}`)
	if r := got.next(t); r.Commit != 0 || r.Closed || !perr.IsClass(r.Err, perr.Rejected) {
		t.Fatalf("result %+v", r)
	}
}

func TestRealtimeDropAndClose(t *testing.T) {
	url, peers := newRealtimeServer(t)
	_, got := dialRealtime(t, RealtimeOptions{URL: url})
	p := <-peers
	_ = p.ws.Close(websocket.StatusGoingAway, "secret reason")
	r := got.next(t)
	if !r.Closed || !perr.IsClass(r.Err, perr.Transient) || strings.Contains(r.Err.Error(), "secret") {
		t.Fatalf("result %+v: want closed, transient, without the reason", r)
	}

	c, got := dialRealtime(t, RealtimeOptions{URL: url})
	<-peers
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if r := got.next(t); !r.Closed || r.Err != nil {
		t.Fatalf("result %+v: want closed without error", r)
	}
	select {
	case r := <-got:
		t.Fatalf("result %+v after Closed", r)
	default:
	}
}

func TestRealtimeHandshake(t *testing.T) {
	for _, tc := range []struct {
		status int
		class  perr.Class
	}{
		{http.StatusUnauthorized, perr.Rejected},
		{http.StatusTooManyRequests, perr.RateLimited},
		{http.StatusServiceUnavailable, perr.Transient},
	} {
		t.Run(fmt.Sprint(tc.status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, `{"error":{"message":"secret detail"}}`)
			}))
			defer srv.Close()
			a, err := NewRealtime(RealtimeOptions{URL: "ws" + strings.TrimPrefix(srv.URL, "http")})
			if err != nil {
				t.Fatal(err)
			}
			_, err = a.Dial(context.Background(), func(transcribe.StreamResult) {})
			if !perr.IsClass(err, tc.class) || strings.Contains(err.Error(), "secret") {
				t.Fatalf("dial: %v, want %s", err, tc.class)
			}
		})
	}
	if _, err := NewRealtime(RealtimeOptions{URL: "https://api.example.org/v1/realtime"}); err == nil {
		t.Fatal("accepted an https URL")
	}
}

// TestRealtimeSpeaches runs against a Speaches server when
// SORANA_SPEACHES_URL names its Realtime endpoint, such as
// "ws://localhost:8000/v1/realtime?model=Systran/faster-whisper-small".
// Speaches sends no deltas, keeps its own VAD on, and transcribes silence
// as nothing: the test checks the protocol round trip, not the text.
func TestRealtimeSpeaches(t *testing.T) {
	url := os.Getenv("SORANA_SPEACHES_URL")
	if url == "" {
		t.Skip("SORANA_SPEACHES_URL not set")
	}
	a, err := NewRealtime(RealtimeOptions{URL: url})
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var finals []transcribe.StreamResult
	done := make(chan struct{}, 4)
	c, err := a.Dial(context.Background(), func(r transcribe.StreamResult) {
		if r.Partial || r.Closed {
			return
		}
		mu.Lock()
		finals = append(finals, r)
		mu.Unlock()
		done <- struct{}{}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	for range 50 {
		if err := c.Append(tone(20 * time.Millisecond)); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		t.Fatal("no final result")
	}
	mu.Lock()
	defer mu.Unlock()
	if r := finals[0]; r.Commit != 0 || r.Err != nil {
		t.Fatalf("result %+v", r)
	}
}
