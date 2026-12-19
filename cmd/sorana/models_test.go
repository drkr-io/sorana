package main

import (
	"strings"
	"testing"
)

func TestModelsFetchNothingEnabled(t *testing.T) {
	code, stdout, stderr := runCLI(t, "models", "fetch", "-config", writeConfig(t, testConfig))
	if code != 0 || !strings.Contains(stdout, "no models enabled") {
		t.Errorf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
}

func TestServeOfflineColdCacheFailsStart(t *testing.T) {
	t.Setenv("SORANA_TEST_KEY", "k")
	cache := t.TempDir()
	cfg := testConfig + "models:\n  enabled: [silero-vad-v6]\n  offline: true\n  cache_dir: " + cache + "\n"
	code, _, stderr := runCLI(t, "serve", "-config", writeConfig(t, cfg))
	if code != 1 || !strings.Contains(stderr, "offline mode") || !strings.Contains(stderr, cache) {
		t.Errorf("exit %d, stderr %q, want an offline-mode failure naming the cache", code, stderr)
	}
}

func TestModelsUsage(t *testing.T) {
	for _, args := range [][]string{{"models"}, {"models", "pull"}, {"models", "fetch", "extra"}} {
		if code, _, _ := runCLI(t, args...); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
}
