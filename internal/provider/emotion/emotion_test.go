package emotion_test

import (
	"context"
	"errors"
	"math"
	"net/url"
	"os"
	"path"
	"strings"
	"testing"
	"time"

	"drkr.io/sorana/internal/models"
	"drkr.io/sorana/internal/provider/emotion"
)

// The adapter's entry must stay opt-in behind the FunASR licence, pinned
// to a commit, and run on the runtime the release platforms ship.
func TestManifestEntry(t *testing.T) {
	m := models.Embedded()
	e := m.Model(emotion.ModelID)
	if e == nil {
		t.Fatalf("manifest lacks %s", emotion.ModelID)
	}
	if !e.License.Acceptance {
		t.Error("licence does not need acceptance")
	}
	if !strings.HasPrefix(e.License.SPDX, "LicenseRef-FunASR") {
		t.Errorf("licence %q is not the FunASR model licence", e.License.SPDX)
	}
	a, ok := e.Platforms[models.AnyPlatform]
	if !ok || len(e.Platforms) != 1 {
		t.Fatalf("platforms = %v, want one %q artefact", e.Platforms, models.AnyPlatform)
	}
	u, err := url.Parse(a.URL)
	if err != nil {
		t.Fatal(err)
	}
	if u.Host != "huggingface.co" || path.Ext(u.Path) != ".onnx" || a.Archive != "" {
		t.Errorf("artefact %s is not a plain ONNX file on Hugging Face", a.URL)
	}
	if e.Runtime != "onnxruntime" || m.RuntimeEntry(e.Runtime) == nil {
		t.Errorf("runtime %q, want the manifest's onnxruntime", e.Runtime)
	}
}

func TestLoadRefusesWithoutAcceptance(t *testing.T) {
	l := models.Embedded().Model(emotion.ModelID).License
	// The file is resolved, as if cached before acceptance was revoked.
	res := &models.Resolved{
		Models:        map[string]string{emotion.ModelID: "/nonexistent/emotion2vec_plus_base.onnx"},
		ONNXRuntime:   "/nonexistent/libonnxruntime.so",
		ORTAPIVersion: 23,
	}
	for name, accepted := range map[string]map[string]string{
		"none":                 nil,
		"other entry":          {"smart-turn-v3.2": l.SHA256},
		"other licence text":   {emotion.ModelID: strings.Repeat("0", 64)},
		"uppercase of the sum": {emotion.ModelID: strings.ToUpper(l.SHA256)},
	} {
		_, err := emotion.Load(emotion.Options{Resolved: res, AcceptedLicenses: accepted})
		if !errors.Is(err, models.ErrLicense) {
			t.Errorf("%s: err = %v, want ErrLicense", name, err)
		}
	}

	// Accepted, the licence no longer blocks: Load gets as far as the
	// missing model or runtime.
	_, err := emotion.Load(emotion.Options{AcceptedLicenses: map[string]string{emotion.ModelID: l.SHA256}})
	if err == nil || errors.Is(err, models.ErrLicense) {
		t.Errorf("accepted, not enabled: err = %v, want a not-fetched error", err)
	}
	_, err = emotion.Load(emotion.Options{Resolved: res, AcceptedLicenses: map[string]string{emotion.ModelID: l.SHA256}})
	if err == nil || errors.Is(err, models.ErrLicense) {
		t.Errorf("accepted, missing runtime: err = %v, want a runtime error", err)
	}
}

// sine returns d of a 220 Hz tone at 0.3 full scale.
func sine(d time.Duration) []int16 {
	s := make([]int16, int(d*emotion.SampleRate/time.Second))
	for i := range s {
		s[i] = int16(math.Round(0.3 * 32767 * math.Sin(2*math.Pi*220*float64(i)/emotion.SampleRate)))
	}
	return s
}

// TestIntegration runs the pinned model on a real ONNX Runtime. It needs
// SORANA_TEST_ORT_LIBRARY and SORANA_TEST_EMOTION2VEC_MODEL, for example
// the paths "sorana models fetch" prints.
func TestIntegration(t *testing.T) {
	lib, model := os.Getenv("SORANA_TEST_ORT_LIBRARY"), os.Getenv("SORANA_TEST_EMOTION2VEC_MODEL")
	if lib == "" || model == "" {
		t.Skip("SORANA_TEST_ORT_LIBRARY or SORANA_TEST_EMOTION2VEC_MODEL is unset")
	}
	m := models.Embedded()
	a, err := emotion.Load(emotion.Options{
		Resolved: &models.Resolved{
			Models:        map[string]string{emotion.ModelID: model},
			ONNXRuntime:   lib,
			ORTAPIVersion: m.RuntimeEntry("onnxruntime").APIVersion,
		},
		AcceptedLicenses: map[string]string{emotion.ModelID: m.Model(emotion.ModelID).License.SHA256},
		Concurrency:      2,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	ctx := context.Background()

	// Reference scores from the export on Python onnxruntime for the same
	// int16 samples.
	want := [emotion.NumLabels]float64{0.93691, 0.05407, 0.00305, 0.00083, 0.00031, 0.00006, 0.00327, 0.00142, 0.00008}
	o, err := a.Classify(ctx, sine(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if o.Speech != time.Second {
		t.Errorf("speech = %v, want 1s", o.Speech)
	}
	for i, s := range o.Scores {
		if math.Abs(float64(s)-want[i]) > 1e-3 {
			t.Errorf("%s = %.5f, want %.5f", emotion.Labels[i], s, want[i])
		}
	}

	// A Turn longer than MaxSpeech is scored over its last MaxSpeech.
	tail := sine(emotion.MaxSpeech)
	long := append(make([]int16, 2*emotion.SampleRate), tail...)
	for i := range 2 * emotion.SampleRate {
		long[i] = int16(i%200*300 - 30000) // loud sawtooth, unlike the tail
	}
	lo, err := a.Classify(ctx, long)
	if err != nil {
		t.Fatal(err)
	}
	to, err := a.Classify(ctx, tail)
	if err != nil {
		t.Fatal(err)
	}
	if lo != to {
		t.Errorf("long Turn scored %v, its last %v scored %v", lo, emotion.MaxSpeech, to)
	}

	if _, err := a.Classify(ctx, sine(emotion.MinSpeech-time.Millisecond)); !errors.Is(err, emotion.ErrTooShort) {
		t.Errorf("short speech: err = %v, want ErrTooShort", err)
	}

	// The Session hook: labelled scores for a Turn, nothing for short
	// speech.
	p, err := a.Observe(ctx, sine(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if p.GetEmotionModel() != emotion.ModelID || len(p.GetEmotions()) != emotion.NumLabels {
		t.Fatalf("observation = %v", p)
	}
	if e := p.GetEmotions()[0]; e.GetLabel() != "angry" || e.GetScore() != float64(o.Scores[0]) {
		t.Errorf("first emotion = %v, want angry %v", e, o.Scores[0])
	}
	if p, err := a.Observe(ctx, sine(emotion.MinSpeech/2)); p != nil || err != nil {
		t.Errorf("short speech observed: %v, %v", p, err)
	}
}
