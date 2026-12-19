package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testConfig = `
socket: {path: /run/user/1000/sorana/agent.sock}
agent: hermes
principals:
  - {name: hermes, unix_uid: 1000, scopes: [agent, call-control]}
providers:
  asr:
    kind: fake
    api_key: {env: SORANA_TEST_KEY}
  tts: {kind: fake, sample_rate: 48000}
`

func writeConfig(t *testing.T, src string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(p, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func runCLI(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errb bytes.Buffer
	code = run(t.Context(), args, &out, &errb)
	return code, out.String(), errb.String()
}

func TestConfigCheck(t *testing.T) {
	path := writeConfig(t, testConfig)

	t.Setenv("SORANA_TEST_KEY", "")
	code, _, stderr := runCLI(t, "config", "check", "-config", path)
	if code != 1 || !strings.Contains(stderr, "providers.asr.api_key: environment variable SORANA_TEST_KEY is not set") {
		t.Errorf("unset secret: exit %d, stderr %q", code, stderr)
	}

	t.Setenv("SORANA_TEST_KEY", "sk-live-secret")
	if code, stdout, stderr := runCLI(t, "config", "check", "-config", path); code != 0 || !strings.Contains(stdout, "ok") {
		t.Errorf("valid config: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}

	bad := writeConfig(t, strings.Replace(testConfig, "sample_rate: 48000", "sample_rate: 44100", 1))
	code, _, stderr = runCLI(t, "config", "check", "-config", bad)
	if code != 1 || !strings.Contains(stderr, "providers.tts.sample_rate: 44100 Hz is not supported") {
		t.Errorf("bad rate: exit %d, stderr %q", code, stderr)
	}
}

func TestConfigDumpRedactsSecrets(t *testing.T) {
	t.Setenv("SORANA_TEST_KEY", "sk-live-secret")
	code, stdout, stderr := runCLI(t, "config", "dump", "-config", writeConfig(t, testConfig))
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}
	if strings.Contains(stdout, "sk-live-secret") {
		t.Fatalf("dump leaks the secret:\n%s", stdout)
	}
	for _, want := range []string{"api_key: {env: SORANA_TEST_KEY} # value redacted", "max: 4"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("dump lacks %q:\n%s", want, stdout)
		}
	}
}

func TestUsageErrors(t *testing.T) {
	for _, args := range [][]string{nil, {"frobnicate"}, {"config"}, {"config", "check", "extra"}, {"serve", "-nope"}} {
		if code, _, _ := runCLI(t, args...); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
}
