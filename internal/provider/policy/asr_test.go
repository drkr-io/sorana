package policy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"drkr.io/sorana/internal/provider/perr"
	"drkr.io/sorana/internal/provider/stt"
	"drkr.io/sorana/internal/provider/transcribe"
	"drkr.io/sorana/provider"
)

// asrServer is a fake OpenAI-compatible transcription server answering
// request n with reply[n], or the last reply beyond them.
type asrServer struct {
	t     *testing.T
	url   string
	mu    sync.Mutex
	hits  int
	reply []func(http.ResponseWriter, *http.Request)
}

func newASRServer(t *testing.T, reply ...func(http.ResponseWriter, *http.Request)) *asrServer {
	s := &asrServer{t: t, reply: reply}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { _, _ = io.Copy(io.Discard, r.Body) }()
		s.mu.Lock()
		n := min(s.hits, len(s.reply)-1)
		s.hits++
		s.mu.Unlock()
		s.reply[n](w, r)
	}))
	t.Cleanup(srv.Close)
	s.url = srv.URL
	return s
}

func (s *asrServer) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hits
}

func (s *asrServer) entry(name string, paid bool) ASREntry {
	a, err := stt.NewOpenAI(stt.OpenAIOptions{BaseURL: s.url, Model: "m"})
	if err != nil {
		s.t.Fatal(err)
	}
	return ASREntry{Entry: Entry{Name: name, Paid: paid}, Batch: a}
}

func transcript(s string) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"text":"`+s+`"}`)
	}
}

func status(code int, body string) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = io.WriteString(w, body)
	}
}

// second is one second of 16 kHz audio.
var second = transcribe.BatchRequest{PCM: make([]int16, 16000)}

type asrFixture struct {
	clk    *manualClock
	health *healthLog
	meter  *meter
	asr    *ASR
}

func newASRFixture(t *testing.T, entries ...ASREntry) *asrFixture {
	f := &asrFixture{clk: newClock(), health: &healthLog{}, meter: &meter{}}
	a, err := NewASR(ASROptions{
		Entries: entries, Clock: f.clk, Meter: f.meter,
		Monitor: NewMonitor(f.clk, time.Minute, f.health.add),
	})
	if err != nil {
		t.Fatal(err)
	}
	f.asr = a
	return f
}

func TestASRRetriesTransientOnce(t *testing.T) {
	srv := newASRServer(t, status(503, `{"error":{"code":"overloaded"}}`), transcript("hello"))
	f := newASRFixture(t, srv.entry("primary", false))
	got, err := f.asr.batch("s1").Transcribe(context.Background(), second)
	if err != nil || got != "hello" {
		t.Fatalf("got %q, %v", got, err)
	}
	if srv.count() != 2 {
		t.Fatalf("%d requests, want 2", srv.count())
	}
	ev := f.meter.recorded()
	if len(ev) != 2 || !perr.IsClass(ev[0].Err, perr.Transient) || ev[0].Retry ||
		ev[1].Err != nil || !ev[1].Retry || ev[1].Audio != time.Second || ev[1].Provider != "primary" {
		t.Fatalf("events %+v: want a failure, then the retry as a duplicate", ev)
	}
}

func TestASRRetryFailsOnce(t *testing.T) {
	srv := newASRServer(t, status(500, ``))
	f := newASRFixture(t, srv.entry("primary", false))
	_, err := f.asr.batch("s1").Transcribe(context.Background(), second)
	if !perr.IsClass(err, perr.Transient) {
		t.Fatalf("got %v, want transient", err)
	}
	if srv.count() != 2 {
		t.Fatalf("%d requests, want one retry", srv.count())
	}
}

func TestASRNeverRetriesRejected(t *testing.T) {
	srv := newASRServer(t, status(400, `{"error":{"type":"invalid_request_error"}}`), transcript("hello"))
	f := newASRFixture(t, srv.entry("primary", false))
	_, err := f.asr.batch("s1").Transcribe(context.Background(), second)
	var pe *perr.Error
	if !perr.IsClass(err, perr.Rejected) || !errors.As(err, &pe) || pe.Provider != "primary" || pe.Status != 400 {
		t.Fatalf("got %v, want rejected from primary", err)
	}
	if srv.count() != 1 || len(f.health.all()) != 0 {
		t.Fatalf("%d requests, health %v: want no retry, no cooldown", srv.count(), f.health.all())
	}
}

func TestASRRateLimitedCoolsDown(t *testing.T) {
	srv := newASRServer(t, status(429, `{"error":{"code":"insufficient_quota"}}`), transcript("hello"))
	f := newASRFixture(t, srv.entry("primary", false))
	p := f.asr.batch("s1")
	if _, err := p.Transcribe(context.Background(), second); !perr.IsClass(err, perr.RateLimited) {
		t.Fatalf("got %v, want rate limited", err)
	}
	if srv.count() != 1 {
		t.Fatalf("%d requests, want no retry", srv.count())
	}
	h := f.health.all()
	if len(h) != 1 || !h[0].Exhausted || h[0].Kind != perr.ASR || h[0].Provider != "primary" || h[0].Cooldown != time.Minute {
		t.Fatalf("health %+v", h)
	}
	if _, err := p.Transcribe(context.Background(), second); !perr.IsClass(err, perr.Exhausted) {
		t.Fatalf("got %v while cooling down, want exhausted", err)
	}
	if srv.count() != 1 {
		t.Fatal("a request was sent while cooling down")
	}
	f.clk.advance(time.Minute)
	if got, err := p.Transcribe(context.Background(), second); err != nil || got != "hello" {
		t.Fatalf("after the cooldown: %q, %v", got, err)
	}
	if h := f.health.all(); len(h) != 2 || h[1].Exhausted {
		t.Fatalf("health %+v: want recovery", h)
	}
}

func TestASRTimeout(t *testing.T) {
	started := make(chan struct{}, 2)
	srv := newASRServer(t, func(_ http.ResponseWriter, r *http.Request) {
		// With the body read, the server notices the client going away.
		_, _ = io.Copy(io.Discard, r.Body)
		started <- struct{}{}
		<-r.Context().Done()
	})
	f := newASRFixture(t, srv.entry("primary", false))
	done := make(chan error, 1)
	go func() {
		_, err := f.asr.batch("s1").Transcribe(context.Background(), second)
		done <- err
	}()
	<-started
	f.clk.advance(BatchDeadline(time.Second) - time.Millisecond)
	select {
	case err := <-done:
		t.Fatalf("ended before its deadline: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	f.clk.advance(time.Millisecond)
	if err := <-done; !perr.IsClass(err, perr.Timeout) {
		t.Fatalf("got %v, want timeout", err)
	}
	if srv.count() != 1 {
		t.Fatalf("%d requests, want no retry after a timeout", srv.count())
	}
}

func TestASRBudgetSpent(t *testing.T) {
	srv := newASRServer(t, transcript("hello"))
	f := newASRFixture(t, srv.entry("primary", false))
	f.meter.spent = true
	if _, err := f.asr.batch("s1").Transcribe(context.Background(), second); !perr.IsClass(err, perr.Exhausted) {
		t.Fatalf("got %v, want exhausted", err)
	}
	if srv.count() != 0 || len(f.health.all()) != 0 {
		t.Fatal("a spent budget sent a request or cooled the provider down")
	}
}

func TestASRFailoverAtSessionStart(t *testing.T) {
	primary := newASRServer(t, status(429, `{"error":{"code":"rate_limit_exceeded"}}`))
	paid := newASRServer(t, transcript("paid"))
	free := newASRServer(t, transcript("free"))
	f := newASRFixture(t, primary.entry("primary", false), paid.entry("paid", true), free.entry("free", false))

	early := f.asr.batch("s1")
	if _, err := early.Transcribe(context.Background(), second); !perr.IsClass(err, perr.RateLimited) {
		t.Fatalf("got %v, want rate limited", err)
	}
	// The running Session stays pinned to its provider.
	if _, err := early.Transcribe(context.Background(), second); !perr.IsClass(err, perr.Exhausted) {
		t.Fatalf("pinned Session got %v, want exhausted", err)
	}
	// A new Session skips the exhausted primary and the paid alternative.
	got, err := f.asr.batch("s2").Transcribe(context.Background(), second)
	if err != nil || got != "free" {
		t.Fatalf("new Session got %q, %v", got, err)
	}
	if paid.count() != 0 || primary.count() != 1 {
		t.Fatalf("requests: primary %d, paid %d", primary.count(), paid.count())
	}
}

func TestASRStreamPrompt(t *testing.T) {
	var mu sync.Mutex
	var prompts []string
	srv := newASRServer(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		prompts = append(prompts, r.FormValue("prompt"))
		n := len(prompts)
		mu.Unlock()
		transcript([]string{"Hello there.", "How are you?"}[min(n-1, 1)])(w, r)
	})
	f := newASRFixture(t, srv.entry("primary", false))
	got := make(chan provider.Transcript, 2)
	st, err := f.asr.ForSession("s1").Open(context.Background(), func(tr provider.Transcript) { got <- tr })
	if err != nil {
		t.Fatal(err)
	}
	for seg := range 2 {
		if err := st.Write(second.PCM); err != nil {
			t.Fatal(err)
		}
		if err := st.Commit(seg); err != nil {
			t.Fatal(err)
		}
		if tr := <-got; tr.Err != nil || tr.Segment != seg {
			t.Fatalf("segment %d: %+v", seg, tr)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(prompts) != 2 || prompts[0] != "" || prompts[1] != "Hello there." {
		t.Fatalf("prompts %q", prompts)
	}
}
