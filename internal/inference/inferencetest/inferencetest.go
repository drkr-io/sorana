// Package inferencetest loads the shared local-inference test fixtures and,
// when the environment provides them, the real models and ONNX Runtime.
//
// Model tests run only when SORANA_TEST_ORT_LIBRARY names an ONNX Runtime
// shared library and SORANA_TEST_MODEL_CACHE names a models.cache_dir into
// which "sorana models fetch" has fetched silero-vad-v6 and
// smart-turn-v3.2. They never download.
package inferencetest

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"drkr.io/sorana/internal/config"
	"drkr.io/sorana/internal/models"
)

// Environment variables that enable model tests.
const (
	EnvORTLibrary = "SORANA_TEST_ORT_LIBRARY"
	EnvModelCache = "SORANA_TEST_MODEL_CACHE"
)

// Reference holds outputs of the Python reference implementations on the
// speech fixture; testdata/reference.json says how they were made.
type Reference struct {
	// Silero is the speech probability of each 512-sample chunk of
	// SileroSignal.
	Silero    []float32 `json:"silero"`
	SmartTurn struct {
		// Complete scores the whole fixture; FirstThirty its first 30%.
		Complete    float32 `json:"complete"`
		FirstThirty float32 `json:"first_30_percent"`
	} `json:"smart_turn"`
}

// SileroPad is the silence around the fixture in SileroSignal, in samples.
const SileroPad = 8000

func dir() string {
	_, f, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(f), "..", "testdata")
}

// Speech returns the fixture: 2.87 s of synthetic (espeak-ng) English
// speech saying a complete question, 16 kHz mono.
func Speech(t testing.TB) []int16 {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir(), "speech.pcm"))
	if err != nil {
		t.Fatal(err)
	}
	pcm := make([]int16, len(b)/2)
	for i := range pcm {
		pcm[i] = int16(binary.LittleEndian.Uint16(b[2*i:]))
	}
	return pcm
}

// SileroSignal returns SileroPad samples of silence, the fixture, then
// SileroPad samples of silence.
func SileroSignal(t testing.TB) []int16 {
	s := make([]int16, SileroPad)
	s = append(s, Speech(t)...)
	return append(s, make([]int16, SileroPad)...)
}

// MelTail returns the reference log-mel features of the fixture's first
// second, frames 680 to 799, mel-major: [80][120].
func MelTail(t testing.TB) []float32 {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir(), "mel-tail.f32"))
	if err != nil {
		t.Fatal(err)
	}
	f := make([]float32, len(b)/4)
	for i := range f {
		f[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[4*i:]))
	}
	return f
}

// Ref returns the reference outputs.
func Ref(t testing.TB) Reference {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir(), "reference.json"))
	if err != nil {
		t.Fatal(err)
	}
	var r Reference
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

// Models resolves the cached models and the ONNX Runtime library, or
// skips the test when the environment does not provide them.
func Models(t testing.TB) *models.Resolved {
	t.Helper()
	lib, cache := os.Getenv(EnvORTLibrary), os.Getenv(EnvModelCache)
	if lib == "" || cache == "" {
		t.Skipf("set %s and %s to run model tests", EnvORTLibrary, EnvModelCache)
	}
	r, err := models.Ensure(context.Background(), models.Embedded(), models.Options{
		CacheDir:   cache,
		Enabled:    []string{config.SileroModel, config.SmartTurnModel},
		Offline:    true,
		ORTLibrary: lib,
	})
	if err != nil {
		t.Fatal(err)
	}
	return r
}
