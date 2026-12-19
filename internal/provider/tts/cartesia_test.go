package tts_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"drkr.io/sorana/expression"
	"drkr.io/sorana/internal/clock"
	"drkr.io/sorana/internal/provider/perr"
	"drkr.io/sorana/internal/provider/tts"
	"drkr.io/sorana/provider"
)

// wsMessage is what the fake server reads: a transcript or a cancel.
type wsMessage struct {
	ModelID    string `json:"model_id"`
	Transcript string `json:"transcript"`
	Voice      struct {
		Mode string `json:"mode"`
		ID   string `json:"id"`
	} `json:"voice"`
	OutputFormat struct {
		Container  string `json:"container"`
		Encoding   string `json:"encoding"`
		SampleRate int    `json:"sample_rate"`
	} `json:"output_format"`
	ContextID string `json:"context_id"`
	Continue  bool   `json:"continue"`
	Flush     bool   `json:"flush"`
	Cancel    bool   `json:"cancel"`
}

// wsPeer is the fake server's side of one connection.
type wsPeer struct {
	ctx  context.Context
	conn *websocket.Conn
}

func (p wsPeer) send(t *testing.T, v any) {
	b, _ := json.Marshal(v)
	if err := p.conn.Write(p.ctx, websocket.MessageText, b); err != nil {
		t.Logf("server write: %v", err)
	}
}

func (p wsPeer) chunk(t *testing.T, contextID string, flushID int, samples []int16) {
	p.send(t, map[string]any{
		"type": "chunk", "context_id": contextID, "flush_id": flushID, "done": false,
		"data": base64.StdEncoding.EncodeToString(le(samples)),
	})
}

func (p wsPeer) done(t *testing.T, contextID string) {
	p.send(t, map[string]any{"type": "done", "context_id": contextID, "done": true})
}

// wsServer is a Cartesia-style fake. on runs for every message read, with
// the context's flush count so far.
type wsServer struct {
	*httptest.Server
	dials atomic.Int32
	mu    sync.Mutex
	msgs  []wsMessage
	// gone is signalled each time a connection's handler returns.
	gone chan struct{}
}

func newWSServer(t *testing.T, on func(p wsPeer, m wsMessage, flushID int)) *wsServer {
	t.Helper()
	s := &wsServer{gone: make(chan struct{}, 16)}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != "ck-test" {
			http.Error(w, `{"error":{"code":"bad_key"}}`, http.StatusUnauthorized)
			return
		}
		if r.Header.Get("Cartesia-Version") == "" {
			t.Error("no Cartesia-Version header")
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { s.gone <- struct{}{} }()
		defer func() { _ = conn.CloseNow() }()
		conn.SetReadLimit(1 << 20)
		s.dials.Add(1)
		p := wsPeer{ctx: r.Context(), conn: conn}
		flushes := map[string]int{}
		for {
			_, b, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			var m wsMessage
			if err := json.Unmarshal(b, &m); err != nil {
				t.Errorf("message: %v", err)
				return
			}
			s.mu.Lock()
			s.msgs = append(s.msgs, m)
			s.mu.Unlock()
			if m.Flush {
				flushes[m.ContextID]++
			}
			on(p, m, flushes[m.ContextID])
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *wsServer) messages() []wsMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.msgs)
}

func (s *wsServer) waitGone(t *testing.T) {
	t.Helper()
	select {
	case <-s.gone:
	case <-time.After(5 * time.Second):
		t.Fatal("connection not closed")
	}
}

func newCartesia(t *testing.T, srv *wsServer, clk clock.Clock) *tts.Cartesia {
	t.Helper()
	a, err := tts.NewCartesia(tts.CartesiaOptions{
		URL:   "ws" + strings.TrimPrefix(srv.URL, "http") + "/tts/websocket",
		Model: "sonic", Voice: "voice-1", SampleRate: 48000, APIKey: "ck-test",
		Expressions: tts.NewMapping([]tts.ExpressionSyntax{
			{Kind: expression.Emotion, Syntax: `<emotion value="{value}"/>`},
		}),
		Clock: clk,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	return a
}

// speak answers each flushed transcript with two chunks and a context's
// end with done.
func speak(t *testing.T) func(p wsPeer, m wsMessage, flushID int) {
	return func(p wsPeer, m wsMessage, flushID int) {
		switch {
		case m.Cancel:
		case m.Transcript != "":
			p.chunk(t, m.ContextID, flushID, ramp(flushID*1000, 480))
			p.chunk(t, m.ContextID, flushID, ramp(flushID*1000+480, 480))
		case !m.Continue:
			p.done(t, m.ContextID)
		}
	}
}

func TestCartesiaStreaming(t *testing.T) {
	srv := newWSServer(t, speak(t))
	c := newCollector()
	st, err := newCartesia(t, srv, nil).Open(t.Context(), c.sink)
	if err != nil {
		t.Fatal(err)
	}
	if d, err := st.Write("Hi [there].", nil); d != 0 || err != nil {
		t.Fatalf("Write = %d, %v", d, err)
	}
	if _, err := st.Write("   ", nil); err != nil { // nothing to speak
		t.Fatal(err)
	}
	d, err := st.Write("Great news!", []expression.Placement{
		at(expression.Emotion, "excited", 0),
		at(expression.Nonverbal, "laugh", 11),
	})
	if d != 1 || err != nil {
		t.Fatalf("Write = %d, %v; want 1 dropped", d, err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	got := c.untilFinal(t)

	want := slices.Concat(ramp(1000, 480), ramp(1480, 480), ramp(2000, 480), ramp(2480, 480))
	if !slices.Equal(pcm(got), want) {
		t.Errorf("PCM differs: got %d samples, want %d", len(pcm(got)), len(want))
	}
	var segs []int
	for _, s := range got {
		if s.Err != nil {
			t.Fatal(s.Err)
		}
		segs = append(segs, s.Segment)
	}
	if want := []int{0, 0, 2, 2, 2}; !slices.Equal(segs, want) {
		t.Errorf("segments = %v, want %v", segs, want)
	}

	msgs := srv.messages()
	if len(msgs) != 3 {
		t.Fatalf("%d messages, want 3: %+v", len(msgs), msgs)
	}
	if got, want := []string{msgs[0].Transcript, msgs[1].Transcript, msgs[2].Transcript},
		[]string{"Hi there.", `<emotion value="excited"/>Great news!`, ""}; !slices.Equal(got, want) {
		t.Errorf("transcripts = %q, want %q", got, want)
	}
	for i, m := range msgs {
		if m.ContextID == "" || m.ContextID != msgs[0].ContextID {
			t.Errorf("message %d context %q", i, m.ContextID)
		}
		if m.ModelID != "sonic" || m.Voice.Mode != "id" || m.Voice.ID != "voice-1" ||
			m.OutputFormat.Container != "raw" || m.OutputFormat.Encoding != "pcm_s16le" || m.OutputFormat.SampleRate != 48000 {
			t.Errorf("message %d = %+v", i, m)
		}
		if last := i == len(msgs)-1; m.Continue == last || m.Flush == last {
			t.Errorf("message %d continue %v flush %v", i, m.Continue, m.Flush)
		}
	}
}

func TestCartesiaSharesOneConnection(t *testing.T) {
	srv := newWSServer(t, speak(t))
	a := newCartesia(t, srv, nil)
	var cs []*collector
	var sts []provider.SynthesisStream
	for range 2 {
		c := newCollector()
		st, err := a.Open(t.Context(), c.sink)
		if err != nil {
			t.Fatal(err)
		}
		cs, sts = append(cs, c), append(sts, st)
	}
	for _, st := range sts {
		if _, err := st.Write("Hello.", nil); err != nil {
			t.Fatal(err)
		}
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range cs {
		if got := pcm(c.untilFinal(t)); len(got) != 960 {
			t.Errorf("got %d samples, want 960", len(got))
		}
	}
	if n := srv.dials.Load(); n != 1 {
		t.Errorf("%d dials, want 1", n)
	}
	msgs := srv.messages()
	if msgs[0].ContextID == msgs[2].ContextID {
		t.Error("streams share a context ID")
	}
}

func TestCartesiaCancelMidStream(t *testing.T) {
	cancelled := make(chan string, 1)
	srv := newWSServer(t, func(p wsPeer, m wsMessage, flushID int) {
		switch {
		case m.Cancel:
			cancelled <- m.ContextID
		case m.Transcript != "":
			p.chunk(t, m.ContextID, flushID, ramp(0, 480)) // then stalls
		}
	})
	ctx, cancel := context.WithCancel(t.Context())
	c := newCollector()
	st, err := newCartesia(t, srv, nil).Open(ctx, c.sink)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Write("A long answer.", nil); err != nil {
		t.Fatal(err)
	}
	if s := c.next(t); len(s.PCM) != 480 || s.Final {
		t.Fatalf("first chunk = %d samples, final %v", len(s.PCM), s.Final)
	}
	cancel()
	select {
	case id := <-cancelled:
		if id != srv.messages()[0].ContextID {
			t.Errorf("cancelled context %q", id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no cancel message")
	}
	c.quiet(t)
	if _, err := st.Write("More.", nil); !errors.Is(err, context.Canceled) {
		t.Errorf("Write after cancel = %v", err)
	}
}

func TestCartesiaErrorMessage(t *testing.T) {
	srv := newWSServer(t, func(p wsPeer, m wsMessage, flushID int) {
		if m.Transcript != "" {
			p.chunk(t, m.ContextID, flushID, ramp(0, 480))
			p.send(t, map[string]any{
				"type": "error", "context_id": m.ContextID, "done": true, "status_code": 429,
				"error_code": "quota_exceeded", "error": "out of credits for: " + m.Transcript,
			})
		}
	})
	a := newCartesia(t, srv, nil)
	c := newCollector()
	st, err := a.Open(t.Context(), c.sink)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Write("Secret words.", nil); err != nil {
		t.Fatal(err)
	}
	got := c.untilFinal(t)
	var e *perr.Error
	if !errors.As(got[len(got)-1].Err, &e) {
		t.Fatalf("final Err = %v", got[len(got)-1].Err)
	}
	if e.Class != perr.RateLimited || e.Status != 429 || e.Code != "quota_exceeded" || !e.AfterAudio || e.Provider != "cartesia" {
		t.Errorf("err = %+v", e)
	}
	if strings.Contains(e.Error(), "Secret") {
		t.Errorf("error message leaks text: %v", e)
	}
	if err := st.Close(); err != nil {
		t.Errorf("Close after failure = %v", err)
	}
	// The connection stays up for other Responses.
	c2 := newCollector()
	if _, err := a.Open(t.Context(), c2.sink); err != nil {
		t.Fatal(err)
	}
	if n := srv.dials.Load(); n != 1 {
		t.Errorf("%d dials, want 1", n)
	}
}

func TestCartesiaConnectionDrop(t *testing.T) {
	srv := newWSServer(t, func(p wsPeer, m wsMessage, flushID int) {
		if m.Transcript != "" {
			p.chunk(t, m.ContextID, flushID, ramp(0, 480))
			_ = p.conn.Close(websocket.StatusInternalError, "")
		}
	})
	a := newCartesia(t, srv, nil)
	c := newCollector()
	st, err := a.Open(t.Context(), c.sink)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Write("Hello.", nil); err != nil {
		t.Fatal(err)
	}
	got := c.untilFinal(t)
	var e *perr.Error
	if !errors.As(got[len(got)-1].Err, &e) || e.Class != perr.Transient || !e.AfterAudio {
		t.Fatalf("final Err = %v, want transient after audio", got[len(got)-1].Err)
	}
	srv.waitGone(t)
	if _, err := a.Open(t.Context(), newCollector().sink); err != nil {
		t.Fatal(err)
	}
	if n := srv.dials.Load(); n != 2 {
		t.Errorf("%d dials, want a redial", n)
	}
}

func TestCartesiaHandshakeRejected(t *testing.T) {
	srv := newWSServer(t, speak(t))
	a, err := tts.NewCartesia(tts.CartesiaOptions{
		URL: "ws" + strings.TrimPrefix(srv.URL, "http"), Voice: "v", SampleRate: 24000, APIKey: "wrong",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	_, err = a.Open(t.Context(), newCollector().sink)
	var e *perr.Error
	if !errors.As(err, &e) || e.Class != perr.Rejected || e.Status != 401 || e.Code != "bad_key" {
		t.Fatalf("Open = %v, want rejected 401", err)
	}
}

func TestCartesiaCloseWithoutText(t *testing.T) {
	srv := newWSServer(t, speak(t))
	c := newCollector()
	st, err := newCartesia(t, srv, nil).Open(t.Context(), c.sink)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Write("<>", nil); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if got := c.untilFinal(t); len(got) != 1 || got[0].Err != nil || len(got[0].PCM) != 0 {
		t.Errorf("chunks = %+v, want one empty Final", got)
	}
	if n := len(srv.messages()); n != 0 {
		t.Errorf("%d messages sent for nothing to speak", n)
	}
}

func TestCartesiaIdleClose(t *testing.T) {
	srv := newWSServer(t, speak(t))
	clk := &manualClock{}
	a := newCartesia(t, srv, clk)
	run := func() {
		c := newCollector()
		st, err := a.Open(t.Context(), c.sink)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.Write("Hello.", nil); err != nil {
			t.Fatal(err)
		}
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}
		c.untilFinal(t)
	}
	run()
	clk.fire()
	srv.waitGone(t)
	run()
	if n := srv.dials.Load(); n != 2 {
		t.Errorf("%d dials, want a redial after the idle close", n)
	}
}

// manualClock runs AfterFunc callbacks when fire is called.
type manualClock struct {
	mu     sync.Mutex
	timers []*manualTimer
}

type manualTimer struct {
	c       *manualClock
	f       func()
	stopped bool
}

func (c *manualClock) Now() time.Time { return time.Time{} }

func (c *manualClock) AfterFunc(_ time.Duration, f func()) clock.Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &manualTimer{c: c, f: f}
	c.timers = append(c.timers, t)
	return t
}

func (t *manualTimer) Stop() bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	was := !t.stopped
	t.stopped = true
	return was
}

func (t *manualTimer) Reset(time.Duration) bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	queued := slices.Contains(t.c.timers, t)
	pending := queued && !t.stopped
	t.stopped = false
	if !queued {
		t.c.timers = append(t.c.timers, t)
	}
	return pending
}

// fire runs every pending timer.
func (c *manualClock) fire() {
	c.mu.Lock()
	ts := c.timers
	c.timers = nil
	c.mu.Unlock()
	for _, t := range ts {
		if !t.Stop() {
			continue
		}
		t.f()
	}
}
