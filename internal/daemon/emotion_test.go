package daemon_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/config"
	"drkr.io/sorana/internal/daemon"
	"drkr.io/sorana/internal/models"
	"drkr.io/sorana/internal/provider/emotion"
)

// emotionConfig is a daemon config for this process's UID, with extra
// YAML appended.
func emotionConfig(t *testing.T, extra string) *config.Config {
	t.Helper()
	sock := filepath.Join(tempDir(t), "run", "agent.sock")
	cfg, err := config.Parse(fmt.Appendf(nil, `
socket: {path: %s}
agent: tester
principals:
  - {name: tester, unix_uid: %d, scopes: [agent, call-control]}
providers:
  asr: {kind: fake}
  tts: {kind: fake, sample_rate: 48000}
%s`, sock, os.Getuid(), extra))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// sessionCapabilities attaches a Session and returns the capabilities
// its session.started announces.
func sessionCapabilities(ctx context.Context, t *testing.T, h *harness) *soranav1.SessionCapabilities {
	t.Helper()
	s := h.connect(ctx)
	if _, err := h.calls.Attach(ctx, fakeJoin()); err != nil {
		t.Fatal(err)
	}
	for {
		m, err := s.Recv()
		if err != nil {
			t.Fatal(err)
		}
		if st := m.GetSessionStarted(); st != nil {
			return st.GetCapabilities()
		}
	}
}

func TestEmotionNeedsLicenceAcceptance(t *testing.T) {
	cfg := emotionConfig(t, "")
	res := &models.Resolved{Models: map[string]string{emotion.ModelID: filepath.Join(t.TempDir(), "emotion2vec_plus_base.onnx")}}
	if _, err := daemon.New(cfg, daemon.Options{Models: res}); !errors.Is(err, models.ErrLicense) {
		t.Fatalf("New without acceptance: err = %v, want ErrLicense", err)
	}
}

func TestEmotionOffByDefault(t *testing.T) {
	h, _ := serve(t, emotionConfig(t, ""), daemon.Options{Version: "1.2.3"})
	if sessionCapabilities(t.Context(), t, h).GetEmotionInference() {
		t.Error("emotion_inference announced without the model")
	}
}

// TestEmotionCapabilityAnnounced loads the real model; it needs
// SORANA_TEST_ORT_LIBRARY and SORANA_TEST_EMOTION2VEC_MODEL.
func TestEmotionCapabilityAnnounced(t *testing.T) {
	lib, model := os.Getenv("SORANA_TEST_ORT_LIBRARY"), os.Getenv("SORANA_TEST_EMOTION2VEC_MODEL")
	if lib == "" || model == "" {
		t.Skip("SORANA_TEST_ORT_LIBRARY or SORANA_TEST_EMOTION2VEC_MODEL is unset")
	}
	m := models.Embedded()
	cfg := emotionConfig(t, fmt.Sprintf("models: {accept_licenses: {%s: %s}}\n", emotion.ModelID, m.Model(emotion.ModelID).License.SHA256))
	res := &models.Resolved{
		Models:        map[string]string{emotion.ModelID: model},
		ONNXRuntime:   lib,
		ORTAPIVersion: m.RuntimeEntry("onnxruntime").APIVersion,
	}
	h, _ := serve(t, cfg, daemon.Options{Version: "1.2.3", Models: res})
	if !sessionCapabilities(t.Context(), t, h).GetEmotionInference() {
		t.Error("emotion_inference not announced with the model loaded")
	}
}
