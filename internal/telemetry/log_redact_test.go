package telemetry_test

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/telemetry"
)

func TestLogHandlerRedactsProtoMessages(t *testing.T) {
	const token, text = "lk-token-51b2", "remind me to call Ana"
	var buf bytes.Buffer
	log := slog.New(telemetry.NewLogHandler(slog.NewJSONHandler(&buf, nil), nil))
	jd := &soranav1.JoinDescriptor{Endpoints: []*soranav1.Endpoint{{Url: "wss://sfu.example.org", Credentials: token}}}
	delta := &soranav1.AgentMessage{Payload: &soranav1.AgentMessage_ResponseDelta{
		ResponseDelta: &soranav1.ResponseDelta{ResponseId: "r1", Text: text},
	}}
	log.Info("attach", "join", jd)
	log.With("msg", delta).Info("agent")
	log.WithGroup("g").Info("nested", slog.Group("inner", "m", delta))
	out := buf.String()
	for _, s := range []string{token, text} {
		if strings.Contains(out, s) {
			t.Errorf("log leaks %q:\n%s", s, out)
		}
	}
	if !strings.Contains(out, "sfu.example.org") || !strings.Contains(out, "r1") {
		t.Errorf("log lost the messages' other fields:\n%s", out)
	}
}
