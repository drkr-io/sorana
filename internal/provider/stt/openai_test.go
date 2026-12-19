package stt

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"drkr.io/sorana/internal/provider/perr"
	"drkr.io/sorana/internal/provider/transcribe"
	"drkr.io/sorana/provider"
	"go.uber.org/goleak"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

// request is what the fake server received.
type request struct {
	auth   string
	fields map[string]string
	wav    []byte
}

func serve(t *testing.T, status int, body string) (*OpenAI, *request) {
	t.Helper()
	got := &request{fields: map[string]string{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/audio/transcriptions" {
			http.NotFound(w, r)
			return
		}
		got.auth = r.Header.Get("Authorization")
		mr, err := r.MultipartReader()
		if err != nil {
			http.Error(w, "not multipart", http.StatusBadRequest)
			return
		}
		for {
			p, err := mr.NextPart()
			if err != nil {
				break
			}
			b, _ := io.ReadAll(p)
			if p.FormName() == "file" {
				got.wav = b
				got.fields["filename"] = p.FileName()
			} else {
				got.fields[p.FormName()] = string(b)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	a, err := NewOpenAI(OpenAIOptions{BaseURL: srv.URL + "/v1/", Model: "whisper-1", Language: "en", APIKey: "sk-secret"})
	if err != nil {
		t.Fatal(err)
	}
	return a, got
}

func TestTranscribeSendsSegment(t *testing.T) {
	a, got := serve(t, 200, `{"text":" Book a table. "}`)
	pcm := []int16{1, -2, 3, 32767}
	text, err := a.Transcribe(context.Background(), transcribe.BatchRequest{PCM: pcm, Prompt: "Hello there."})
	if err != nil {
		t.Fatal(err)
	}
	if text != "Book a table." {
		t.Fatalf("text %q", text)
	}
	if got.auth != "Bearer sk-secret" {
		t.Fatalf("authorization %q", got.auth)
	}
	want := map[string]string{"model": "whisper-1", "response_format": "json", "language": "en",
		"prompt": "Hello there.", "filename": "segment.wav"}
	for k, v := range want {
		if got.fields[k] != v {
			t.Errorf("field %s = %q, want %q", k, got.fields[k], v)
		}
	}
	w := got.wav
	if len(w) != 44+2*len(pcm) || string(w[0:4]) != "RIFF" || string(w[8:12]) != "WAVE" || string(w[36:40]) != "data" {
		t.Fatalf("not a WAV file: % x", w[:min(len(w), 44)])
	}
	le := binary.LittleEndian
	if ch, rate, bits := le.Uint16(w[22:]), le.Uint32(w[24:]), le.Uint16(w[34:]); ch != 1 || rate != 16000 || bits != 16 {
		t.Fatalf("format %d ch %d Hz %d bit", ch, rate, bits)
	}
	if n := le.Uint32(w[40:]); n != uint32(2*len(pcm)) {
		t.Fatalf("data size %d", n)
	}
	for i, s := range pcm {
		if v := int16(le.Uint16(w[44+2*i:])); v != s {
			t.Fatalf("sample %d = %d, want %d", i, v, s)
		}
	}
}

// The Session's language hint, as an ISO 639-1 code, takes precedence
// over the configured language.
func TestTranscribeSessionLanguage(t *testing.T) {
	a, got := serve(t, 200, `{"text":"ahoj"}`)
	h := &provider.LanguageHint{}
	h.Set("sk-SK")
	if _, err := a.Transcribe(provider.WithLanguageHint(context.Background(), h), transcribe.BatchRequest{PCM: []int16{1}}); err != nil {
		t.Fatal(err)
	}
	if got.fields["language"] != "sk" {
		t.Fatalf("language %q, want sk", got.fields["language"])
	}
}

func TestTranscribeOmitsEmptyPrompt(t *testing.T) {
	a, got := serve(t, 200, `{"text":""}`)
	text, err := a.Transcribe(context.Background(), transcribe.BatchRequest{PCM: []int16{1}})
	if err != nil || text != "" {
		t.Fatalf("got %q, %v", text, err)
	}
	if _, ok := got.fields["prompt"]; ok {
		t.Fatal("empty prompt sent")
	}
}

func TestTranscribeErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		class  perr.Class
		code   string
	}{
		{"unauthorized", 401, `{"error":{"message":"Incorrect API key sk-secret","type":"invalid_request_error","code":"invalid_api_key"}}`, perr.Rejected, "invalid_api_key"},
		{"bad request", 400, `{"error":{"message":"audio too short","type":"invalid_request_error"}}`, perr.Rejected, "invalid_request_error"},
		{"rate limited", 429, `{"error":{"message":"slow down","code":"rate_limit_exceeded"}}`, perr.RateLimited, "rate_limit_exceeded"},
		{"quota", 403, `{"error":{"message":"You exceeded your quota","code":"insufficient_quota"}}`, perr.RateLimited, "insufficient_quota"},
		{"server error", 503, `upstream unavailable`, perr.Transient, ""},
		{"free text code", 500, `{"error":{"code":"the user said hello"}}`, perr.Transient, ""},
		{"malformed", 200, `{"txt":"hello"}`, perr.Protocol, ""},
		{"not json", 200, `hello`, perr.Protocol, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := serve(t, tc.status, tc.body)
			_, err := a.Transcribe(context.Background(), transcribe.BatchRequest{PCM: []int16{1}, Prompt: "private words"})
			var pe *perr.Error
			if !errors.As(err, &pe) {
				t.Fatalf("error %v is not a provider error", err)
			}
			if pe.Kind != perr.ASR || pe.Provider != "openai" || pe.Class != tc.class || pe.Code != tc.code {
				t.Fatalf("got %+v, want class %s code %q", pe, tc.class, tc.code)
			}
			if tc.status != 200 && pe.Status != tc.status {
				t.Fatalf("status %d", pe.Status)
			}
			for _, leak := range []string{"sk-secret", "private words", "said hello", "exceeded your", "Incorrect", "127.0.0.1"} {
				if strings.Contains(err.Error(), leak) {
					t.Fatalf("error %q leaks %q", err, leak)
				}
			}
		})
	}
}

func TestTranscribeConnectionError(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	a, err := NewOpenAI(OpenAIOptions{BaseURL: srv.URL + "/v1?key=sk-secret", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = a.Transcribe(context.Background(), transcribe.BatchRequest{PCM: []int16{1}})
	if !perr.IsClass(err, perr.Transient) {
		t.Fatalf("got %v, want transient", err)
	}
	if strings.Contains(err.Error(), "sk-secret") || strings.Contains(err.Error(), srv.URL) {
		t.Fatalf("error %q leaks the URL", err)
	}
}

func TestTranscribeCancelled(t *testing.T) {
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-block }))
	defer srv.Close()
	defer close(block)
	a, err := NewOpenAI(OpenAIOptions{BaseURL: srv.URL, Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := a.Transcribe(ctx, transcribe.BatchRequest{PCM: []int16{1}}); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context.Canceled", err)
	}
}
