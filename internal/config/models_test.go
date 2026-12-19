package config_test

import (
	"errors"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"drkr.io/sorana/internal/config"
)

func TestModelsDefaults(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("the macOS cache directory ignores XDG_CACHE_HOME")
	}
	t.Setenv("XDG_CACHE_HOME", "/var/cache/test")
	c, err := config.Parse([]byte(valid + "models:\n  enabled: [silero-vad-v6, smart-turn-v3.2]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join("/var/cache/test", "sorana", "models"); c.Models.CacheDir != want {
		t.Errorf("models.cache_dir = %q, want %q", c.Models.CacheDir, want)
	}
	if c.Models.Offline {
		t.Error("offline by default")
	}
}

func TestModelsValidation(t *testing.T) {
	src := valid + `models:
  enabled: [silero-vad-v6, whisper, silero-vad-v6]
  cache_dir: relative/cache
  accept_licenses:
    smart-turn-v3.2: 0D66
    nope: 0d66364067f678c08586ebb60a16a2aed4fa081ec11057df35585759ce0e774f
  onnxruntime:
    library: libonnxruntime.so
`
	_, err := config.Parse([]byte(src))
	var ve *config.ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("err = %v, want a ValidationError", err)
	}
	var got []string
	for _, p := range ve.Problems {
		got = append(got, p.Path)
	}
	for _, want := range []string{
		"models.cache_dir",
		"models.enabled[1]",
		"models.enabled[2]",
		"models.accept_licenses.nope",
		"models.accept_licenses.smart-turn-v3.2",
		"models.onnxruntime.library",
	} {
		if !slices.Contains(got, want) {
			t.Errorf("problems lack %s:\n%v", want, err)
		}
	}
	if !strings.Contains(err.Error(), `unknown model "whisper"; one of silero-vad-v6, smart-turn-v3.2`) {
		t.Errorf("unknown model message lacks the known IDs:\n%v", err)
	}
}
