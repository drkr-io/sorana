package daemon_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"google.golang.org/grpc/codes"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/config"
	"drkr.io/sorana/internal/daemon"
	"drkr.io/sorana/internal/telemetry"
	"drkr.io/sorana/internal/testsupport/fake"
)

// lockedBuffer is a log sink safe for concurrent writers and a reader.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// TestNoSecretOrTextInLogsOrSpans drives a Session with known secrets and
// conversation text through the daemon, with debug logging on, and checks
// that none of them reaches a log line, a span or an error returned to a
// caller: the provider API key, the Join descriptor's credentials and
// media key, the user's transcript and the Agent's Response text, which
// the TTS provider also echoes back in its error body.
func TestNoSecretOrTextInLogsOrSpans(t *testing.T) {
	const (
		apiKey     = "sk-privacy-0d9e7c51"
		token      = "lk-cred-privacy-41aa"
		mediaKey   = "mk-privacy-b77f20"
		transcript = "purple elephants whisper quietly"
		reply      = "the moon is made of basalt"
	)
	forbidden := []string{
		apiKey, token, mediaKey, base64.StdEncoding.EncodeToString([]byte(mediaKey)),
		transcript, "elephants", reply, "basalt",
	}

	var (
		ttsMu     sync.Mutex
		ttsBodies []string
		ttsAuth   []string
	)
	tts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		ttsMu.Lock()
		ttsBodies = append(ttsBodies, string(b))
		ttsAuth = append(ttsAuth, r.Header.Get("Authorization"))
		ttsMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = fmt.Fprintf(w, `{"error":{"message":"cannot say %q for key %s","code":"server_error"}}`, reply, apiKey)
	}))
	t.Cleanup(tts.Close)
	t.Setenv("SORANA_PRIVACY_TTS_KEY", apiKey)

	sock := filepath.Join(tempDir(t), "run", "agent.sock")
	cfg, err := config.Parse(fmt.Appendf(nil, `
socket: {path: %s}
agent: tester
principals:
  - {name: tester, unix_uid: %d, scopes: [agent, call-control]}
providers:
  asr: {kind: fake}
  tts: {kind: openai, sample_rate: 24000, base_url: "%s/v1", model: m, voice: v, api_key: {env: SORANA_PRIVACY_TTS_KEY}}
telemetry: {log_level: debug}
`, sock, os.Getuid(), tts.URL))
	if err != nil {
		t.Fatal(err)
	}

	var logs lockedBuffer
	log := slog.New(telemetry.NewLogHandler(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: cfg.Telemetry.Level()}), []byte("test-salt")))
	spans := tracetest.NewInMemoryExporter()
	tel, err := telemetry.New(telemetry.Options{Log: log, SpanProcessor: sdktrace.NewSimpleSpanProcessor(spans), ASR: "fake", TTS: "openai"})
	if err != nil {
		t.Fatal(err)
	}
	pcm := (&fake.Fixture{}).Silence(200 * time.Millisecond).Speech(time.Second).Silence(3 * time.Second).PCM()
	d, err := daemon.NewWithFakes(cfg, daemon.Options{Version: "1.2.3", Log: log, Telemetry: tel}, []string{transcript}, pcm)
	if err != nil {
		t.Fatal(err)
	}
	h, _ := serveDaemon(t, cfg, d)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	agent := h.connect(ctx)

	// Errors returned to callers are output too.
	var outputs []string
	leaky := &soranav1.AttachRequest{JoinDescriptor: &soranav1.JoinDescriptor{
		Endpoints: []*soranav1.Endpoint{{
			Url: "wss://sfu.example.org/?access_token=" + token, Credentials: token,
			Purpose: soranav1.EndpointPurpose_ENDPOINT_PURPOSE_PUBLISH,
		}},
		EncryptionMode: soranav1.EncryptionMode_ENCRYPTION_MODE_GCM,
		Keys:           []*soranav1.MediaKey{{ParticipantIdentity: "caller", Key: []byte(mediaKey)}},
	}}
	_, err = h.calls.Attach(ctx, leaky)
	wantCode(t, err, codes.InvalidArgument)
	outputs = append(outputs, err.Error())

	join := &soranav1.JoinDescriptor{
		Endpoints: []*soranav1.Endpoint{
			{Url: "fake://sfu", Credentials: token, Purpose: soranav1.EndpointPurpose_ENDPOINT_PURPOSE_PUBLISH},
			{Url: "fake://sfu", Credentials: token, Purpose: soranav1.EndpointPurpose_ENDPOINT_PURPOSE_SUBSCRIBE},
		},
		EncryptionMode: soranav1.EncryptionMode_ENCRYPTION_MODE_GCM,
		Keys:           []*soranav1.MediaKey{{ParticipantIdentity: "caller", Key: []byte(mediaKey)}},
	}
	r, err := h.calls.Attach(ctx, &soranav1.AttachRequest{JoinDescriptor: join})
	if err != nil {
		t.Fatal(err)
	}
	sid := r.GetSessionId()
	_, err = h.calls.UpdateKeys(ctx, &soranav1.UpdateKeysRequest{SessionId: sid, Keys: join.GetKeys()})
	wantCode(t, err, codes.FailedPrecondition)
	outputs = append(outputs, err.Error())

	// The user's Turn commits with the scripted transcript; the Agent
	// answers it and the TTS provider fails the Response.
	failed := false
	for !failed {
		m, err := agent.Recv()
		if err != nil {
			t.Fatalf("Recv: %v (no failed Response yet)", err)
		}
		if tt := m.GetTurnTranscript(); tt.GetCommitted() {
			if tt.GetText() != transcript {
				t.Fatalf("committed transcript %q, want %q", tt.GetText(), transcript)
			}
			for _, p := range []*soranav1.AgentMessage{
				{SessionId: sid, Payload: &soranav1.AgentMessage_ResponseStart{ResponseStart: &soranav1.ResponseStart{ResponseId: "r1", TurnId: tt.GetTurnId()}}},
				{SessionId: sid, Payload: &soranav1.AgentMessage_ResponseDelta{ResponseDelta: &soranav1.ResponseDelta{ResponseId: "r1", Text: reply}}},
				{SessionId: sid, Payload: &soranav1.AgentMessage_ResponseDone{ResponseDone: &soranav1.ResponseDone{ResponseId: "r1"}}},
			} {
				if err := agent.Send(p); err != nil {
					t.Fatal(err)
				}
			}
		}
		failed = m.GetResponseState().GetReason() == soranav1.ResponseEndReason_RESPONSE_END_REASON_FAILED
	}
	if _, err := h.calls.Detach(ctx, &soranav1.DetachRequest{SessionId: sid}); err != nil {
		t.Fatal(err)
	}
	h.stop()
	stubs := spans.GetSpans()
	if err := tel.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}

	// The secrets and text did reach their destinations.
	ttsMu.Lock()
	reached := len(ttsBodies) > 0 && strings.Contains(ttsBodies[0], "basalt") && ttsAuth[0] == "Bearer "+apiKey
	ttsMu.Unlock()
	if !reached {
		t.Fatal("the TTS provider did not get the Response text with the API key")
	}

	out := logs.String()
	for _, want := range []string{`"level":"DEBUG"`, "DEBUG FLAG ON", `"destination":"tts"`, `"data_class":"text"`} {
		if !strings.Contains(out, want) {
			t.Errorf("logs lack %q", want)
		}
	}
	if len(stubs) == 0 {
		t.Error("no spans recorded")
	}
	for name, s := range map[string]string{
		"logs":   out,
		"spans":  fmt.Sprintf("%+v", stubs),
		"errors": strings.Join(outputs, "\n"),
	} {
		for _, f := range forbidden {
			if strings.Contains(s, f) {
				t.Errorf("%s contain %q:\n%s", name, f, s)
			}
		}
	}
}
