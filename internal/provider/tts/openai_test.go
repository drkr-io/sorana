package tts_test

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"go.uber.org/goleak"

	"drkr.io/sorana/expression"
	"drkr.io/sorana/internal/provider/perr"
	"drkr.io/sorana/internal/provider/tts"
	"drkr.io/sorana/provider"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

// collector gathers one stream's Synthesis chunks.
type collector struct{ ch chan provider.Synthesis }

func newCollector() *collector { return &collector{ch: make(chan provider.Synthesis, 1024)} }

func (c *collector) sink(s provider.Synthesis) { c.ch <- s }

// untilFinal returns the chunks up to and including the Final one.
func (c *collector) untilFinal(t *testing.T) []provider.Synthesis {
	t.Helper()
	var got []provider.Synthesis
	for {
		select {
		case s := <-c.ch:
			got = append(got, s)
			if s.Final {
				return got
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no Final chunk; got %d chunks", len(got))
		}
	}
}

// next returns the next chunk.
func (c *collector) next(t *testing.T) provider.Synthesis {
	t.Helper()
	select {
	case s := <-c.ch:
		return s
	case <-time.After(5 * time.Second):
		t.Fatal("no chunk")
	}
	return provider.Synthesis{}
}

// quiet checks that no chunk arrives for a short while.
func (c *collector) quiet(t *testing.T) {
	t.Helper()
	select {
	case s := <-c.ch:
		t.Errorf("unexpected chunk after cancellation: %+v", s)
	case <-time.After(50 * time.Millisecond):
	}
}

func pcm(c []provider.Synthesis) []int16 {
	var out []int16
	for _, s := range c {
		out = append(out, s.PCM...)
	}
	return out
}

func ramp(start, n int) []int16 {
	s := make([]int16, n)
	for i := range s {
		s[i] = int16(start + i*7)
	}
	return s
}

func le(samples []int16) []byte {
	b := make([]byte, 2*len(samples))
	for i, v := range samples {
		binary.LittleEndian.PutUint16(b[2*i:], uint16(v))
	}
	return b
}

type speechRequest struct {
	Model          string `json:"model"`
	Input          string `json:"input"`
	Voice          string `json:"voice"`
	ResponseFormat string `json:"response_format"`
	StreamFormat   string `json:"stream_format"`
}

// speechServer serves /v1/audio/speech with respond and records each
// request's input.
type speechServer struct {
	*httptest.Server
	mu     sync.Mutex
	inputs []string
}

func newSpeechServer(t *testing.T, respond func(w http.ResponseWriter, r *http.Request, req speechRequest, n int)) *speechServer {
	t.Helper()
	s := &speechServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req speechRequest
		if r.Method != http.MethodPost || r.URL.Path != "/v1/audio/speech" {
			t.Errorf("request %s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer sk-test" {
			t.Errorf("Authorization = %q", got)
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("body: %v", err)
		}
		if req.Model != "orpheus" || req.Voice != "tara" || req.ResponseFormat != "pcm" || req.StreamFormat != "sse" {
			t.Errorf("request = %+v", req)
		}
		s.mu.Lock()
		s.inputs = append(s.inputs, req.Input)
		n := len(s.inputs) - 1
		s.mu.Unlock()
		respond(w, r, req, n)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *speechServer) requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.inputs)
}

func newOpenAI(t *testing.T, srv *speechServer, rate int) *tts.OpenAI {
	t.Helper()
	a, err := tts.NewOpenAI(tts.OpenAIOptions{
		BaseURL: srv.URL + "/v1/", Model: "orpheus", Voice: "tara", SampleRate: rate, APIKey: "sk-test",
		Expressions: tts.NewMapping([]tts.ExpressionSyntax{
			{Kind: expression.Nonverbal, Value: "laugh", Syntax: "<laugh>"},
		}),
		Client: srv.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// writeSSE writes audio as speech.audio.delta events of odd byte sizes,
// then speech.audio.done.
func writeSSE(w http.ResponseWriter, audio []byte) {
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	for len(audio) > 0 {
		n := min(301, len(audio))
		ev, _ := json.Marshal(map[string]string{"type": "speech.audio.delta", "audio": base64.StdEncoding.EncodeToString(audio[:n])})
		_, _ = fmt.Fprintf(w, "event: speech.audio.delta\ndata: %s\n\n", ev)
		audio = audio[n:]
	}
	_, _ = fmt.Fprint(w, "data: {\"type\":\"speech.audio.done\",\"usage\":{\"input_tokens\":3}}\n\n")
}

func TestOpenAISSE(t *testing.T) {
	segs := [][]int16{ramp(0, 960), ramp(5000, 1440)}
	srv := newSpeechServer(t, func(w http.ResponseWriter, _ *http.Request, _ speechRequest, n int) {
		writeSSE(w, le(segs[n]))
	})
	c := newCollector()
	st, err := newOpenAI(t, srv, 48000).Open(t.Context(), c.sink)
	if err != nil {
		t.Fatal(err)
	}
	if d, err := st.Write("Hello <there>.", nil); d != 0 || err != nil {
		t.Fatalf("Write = %d, %v", d, err)
	}
	d, err := st.Write("That is funny.", []expression.Placement{
		at(expression.Nonverbal, "laugh", 14),
		at(expression.Nonverbal, "sniffle", 0),
	})
	if d != 1 || err != nil {
		t.Fatalf("Write = %d, %v; want 1 dropped", d, err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	got := c.untilFinal(t)

	if want := []string{"Hello there.", "That is funny.<laugh>"}; !slices.Equal(srv.requests(), want) {
		t.Errorf("inputs = %q, want %q", srv.requests(), want)
	}
	if want := slices.Concat(segs...); !slices.Equal(pcm(got), want) {
		t.Errorf("PCM differs: got %d samples, want %d", len(pcm(got)), len(want))
	}
	last := -1
	for _, s := range got {
		if s.Err != nil {
			t.Fatal(s.Err)
		}
		if s.Segment < last {
			t.Errorf("Segment went back from %d to %d", last, s.Segment)
		}
		last = s.Segment
	}
	if got[0].Segment != 0 || last != 1 {
		t.Errorf("segments run %d..%d, want 0..1", got[0].Segment, last)
	}
}

func TestOpenAIRawPCMResampled(t *testing.T) {
	in := ramp(0, 2400) // 100 ms at 24 kHz
	srv := newSpeechServer(t, func(w http.ResponseWriter, _ *http.Request, _ speechRequest, _ int) {
		w.Header().Set("Content-Type", "audio/pcm")
		b := le(in)
		for len(b) > 0 {
			n := min(333, len(b)) // splits samples
			_, _ = w.Write(b[:n])
			w.(http.Flusher).Flush()
			b = b[n:]
		}
	})
	c := newCollector()
	st, err := newOpenAI(t, srv, 24000).Open(t.Context(), c.sink)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Write("Hi.", nil); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	got := pcm(c.untilFinal(t))
	// 48 kHz output: twice the input, plus the resampler's flushed tail.
	if len(got) < 2*len(in) || len(got) > 2*len(in)+256 {
		t.Errorf("got %d samples at 48 kHz for %d at 24 kHz", len(got), len(in))
	}
}

func TestOpenAIErrors(t *testing.T) {
	for _, tc := range []struct {
		name       string
		respond    func(w http.ResponseWriter)
		class      perr.Class
		status     int
		code       string
		afterAudio bool
	}{
		{
			name: "429",
			respond: func(w http.ResponseWriter) {
				http.Error(w, `{"error":{"message":"slow down, you said: secret text","type":"requests","code":"rate_limit_exceeded"}}`, http.StatusTooManyRequests)
			},
			class: perr.RateLimited, status: 429, code: "rate_limit_exceeded",
		},
		{
			name: "quota as 400",
			respond: func(w http.ResponseWriter) {
				http.Error(w, `{"error":{"code":"insufficient_quota"}}`, http.StatusBadRequest)
			},
			class: perr.RateLimited, status: 400, code: "insufficient_quota",
		},
		{
			name: "401",
			respond: func(w http.ResponseWriter) {
				http.Error(w, `{"error":{"type":"invalid_api_key"}}`, http.StatusUnauthorized)
			},
			class: perr.Rejected, status: 401, code: "invalid_api_key",
		},
		{
			name:    "422 free text body",
			respond: func(w http.ResponseWriter) { http.Error(w, "voice not found", http.StatusUnprocessableEntity) },
			class:   perr.Rejected, status: 422,
		},
		{
			name:    "503",
			respond: func(w http.ResponseWriter) { w.WriteHeader(http.StatusServiceUnavailable) },
			class:   perr.Transient, status: 503,
		},
		{
			name: "unsupported content type",
			respond: func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "audio/mpeg")
				_, _ = w.Write([]byte{0xff, 0xfb})
			},
			class: perr.Protocol, status: 200, code: "audio.mpeg",
		},
		{
			name: "SSE error event after audio",
			respond: func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprintf(w, "data: {\"type\":\"speech.audio.delta\",\"audio\":%q}\n\n", base64.StdEncoding.EncodeToString(le(ramp(0, 480))))
				_, _ = fmt.Fprint(w, "data: {\"type\":\"error\",\"error\":{\"type\":\"server_error\",\"message\":\"boom\"}}\n\n")
			},
			class: perr.Transient, code: "server_error", afterAudio: true,
		},
		{
			name: "malformed SSE event",
			respond: func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, "data: {nope\n\n")
			},
			class: perr.Protocol,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newSpeechServer(t, func(w http.ResponseWriter, _ *http.Request, _ speechRequest, _ int) { tc.respond(w) })
			c := newCollector()
			st, err := newOpenAI(t, srv, 48000).Open(t.Context(), c.sink)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := st.Write("Hello.", nil); err != nil {
				t.Fatal(err)
			}
			got := c.untilFinal(t)
			var e *perr.Error
			if !errors.As(got[len(got)-1].Err, &e) {
				t.Fatalf("final Err = %v, want *perr.Error", got[len(got)-1].Err)
			}
			if e.Class != tc.class || e.Status != tc.status || e.Code != tc.code || e.AfterAudio != tc.afterAudio || e.Provider != "openai" {
				t.Errorf("err = %+v, want class %v status %d code %q afterAudio %v", e, tc.class, tc.status, tc.code, tc.afterAudio)
			}
			if _, err := st.Write("More.", nil); err == nil {
				t.Error("Write after failure succeeded")
			}
		})
	}
}

func TestOpenAIConnectionRefused(t *testing.T) {
	srv := newSpeechServer(t, func(http.ResponseWriter, *http.Request, speechRequest, int) {})
	a := newOpenAI(t, srv, 48000)
	srv.Close()
	c := newCollector()
	st, err := a.Open(t.Context(), c.sink)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Write("Hello.", nil); err != nil {
		t.Fatal(err)
	}
	got := c.untilFinal(t)
	if err := got[len(got)-1].Err; !perr.IsClass(err, perr.Transient) {
		t.Errorf("err = %v, want transient", err)
	}
}

func TestOpenAICancelMidStream(t *testing.T) {
	aborted := make(chan struct{})
	srv := newSpeechServer(t, func(w http.ResponseWriter, r *http.Request, _ speechRequest, _ int) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: {\"type\":\"speech.audio.delta\",\"audio\":%q}\n\n", base64.StdEncoding.EncodeToString(le(ramp(0, 960))))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(aborted)
	})
	ctx, cancel := context.WithCancel(t.Context())
	c := newCollector()
	st, err := newOpenAI(t, srv, 48000).Open(ctx, c.sink)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Write("A long answer.", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Write("Never requested.", nil); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if s := c.next(t); len(s.PCM) != 960 || s.Final {
		t.Fatalf("first chunk = %d samples, final %v", len(s.PCM), s.Final)
	}
	cancel()
	select {
	case <-aborted:
	case <-time.After(5 * time.Second):
		t.Fatal("request not aborted")
	}
	c.quiet(t)
	if n := len(srv.requests()); n != 1 {
		t.Errorf("%d requests, want 1", n)
	}
	if _, err := st.Write("After.", nil); !errors.Is(err, tts.ErrClosed) {
		t.Errorf("Write after Close = %v", err)
	}
}

func at(kind expression.Kind, value string, offset int) expression.Placement {
	return expression.Placement{Expression: expression.Expression{Kind: kind, Value: value}, TextOffset: offset}
}
