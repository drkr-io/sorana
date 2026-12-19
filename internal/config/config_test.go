package config_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"drkr.io/sorana/internal/config"
)

const valid = `
socket:
  path: /run/user/1000/sorana/agent.sock
agent: hermes
principals:
  - name: hermes
    unix_uid: 1000
    scopes: [agent]
  - name: matrix
    mtls_uri_san: spiffe://example.org/matrix
    scopes: [call-control]
providers:
  asr:
    kind: fake
  tts:
    kind: fake
    sample_rate: 24000
`

func TestParseValidAppliesDefaults(t *testing.T) {
	c, err := config.Parse([]byte(valid))
	if err != nil {
		t.Fatal(err)
	}
	if c.Sessions.Max != config.DefaultMaxSessions {
		t.Errorf("sessions.max = %d, want %d", c.Sessions.Max, config.DefaultMaxSessions)
	}
}

func TestDefaultSocketPath(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("the macOS default is under the home directory")
	}
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/42")
	c, err := config.Parse([]byte(strings.Replace(valid, "  path: /run/user/1000/sorana/agent.sock\n", "", 1)))
	if err != nil {
		t.Fatal(err)
	}
	if want := "/run/user/42/sorana/agent.sock"; c.Socket.Path != want {
		t.Errorf("socket.path = %q, want %q", c.Socket.Path, want)
	}

	t.Setenv("XDG_RUNTIME_DIR", "")
	_, err = config.Parse([]byte(strings.Replace(valid, "  path: /run/user/1000/sorana/agent.sock\n", "", 1)))
	if err == nil || !strings.Contains(err.Error(), "socket.path: not set") {
		t.Errorf("err = %v, want socket.path reported", err)
	}
}

func TestInvalidConfigs(t *testing.T) {
	for _, tc := range []struct {
		name string
		old  string
		new  string
		// want lists "path: message fragment" problems.
		want []string
	}{
		{
			name: "tts rate",
			old:  "sample_rate: 24000", new: "sample_rate: 22050",
			want: []string{"providers.tts.sample_rate: 22050 Hz is not supported"},
		},
		{
			name: "tts rate missing",
			old:  "    sample_rate: 24000\n", new: "",
			want: []string{"providers.tts.sample_rate: 0 Hz is not supported"},
		},
		{
			name: "inline secret",
			old:  "kind: fake\n  tts:", new: "kind: fake\n    api_key: sk-inline-1234\n  tts:",
			want: []string{"providers.asr.api_key: inline secrets are not allowed"},
		},
		{
			name: "secret with env and file",
			old:  "kind: fake\n  tts:", new: "kind: fake\n    api_key: {env: A, file: /b}\n  tts:",
			want: []string{"providers.asr.api_key: set exactly one of env and file"},
		},
		{
			name: "relative secret file",
			old:  "    sample_rate: 24000\n", new: "    sample_rate: 24000\n    api_key: {file: key.txt}\n",
			want: []string{`providers.tts.api_key.file: "key.txt" is not an absolute path`},
		},
		{
			name: "unknown scope",
			old:  "scopes: [agent]", new: "scopes: [agent, admin]",
			want: []string{`principals[0].scopes[1]: unknown scope "admin"`},
		},
		{
			name: "principal with uid and san",
			old:  "    unix_uid: 1000\n", new: "    unix_uid: 1000\n    mtls_uri_san: spiffe://x/y\n",
			want: []string{"principals[0]: set exactly one of unix_uid and mtls_uri_san"},
		},
		{
			name: "duplicate uid",
			old:  "    mtls_uri_san: spiffe://example.org/matrix\n", new: "    unix_uid: 1000\n",
			want: []string{"principals[1].unix_uid: UID 1000 is already mapped"},
		},
		{
			name: "agent lacks scope",
			old:  "agent: hermes", new: "agent: matrix",
			want: []string{`agent: Principal "matrix" lacks the agent scope`},
		},
		{
			name: "unknown agent",
			old:  "agent: hermes", new: "agent: nobody",
			want: []string{`agent: no Principal named "nobody"`},
		},
		{
			name: "session cap",
			old:  "agent: hermes", new: "agent: hermes\nsessions:\n  max: -1",
			want: []string{"sessions.max: -1; must be at least 1"},
		},
		{
			name: "relative socket",
			old:  "path: /run/user/1000/sorana/agent.sock", new: "path: agent.sock",
			want: []string{`socket.path: "agent.sock" is not an absolute path`},
		},
		{
			name: "socket path too long",
			old:  "path: /run/user/1000/sorana/agent.sock", new: "path: /" + strings.Repeat("x", config.MaxSocketPath),
			want: []string{fmt.Sprintf("socket.path: %d bytes long; the platform limit is %d", config.MaxSocketPath+1, config.MaxSocketPath)},
		},
		{
			name: "unknown provider kind",
			old:  "kind: fake\n  tts:", new: "kind: whisper\n  tts:",
			want: []string{`providers.asr.kind: unknown kind "whisper"`},
		},
		{
			name: "several problems at once",
			old:  "sample_rate: 24000", new: "sample_rate: 8000\n    api_key: inline",
			want: []string{
				"providers.tts.sample_rate: 8000 Hz",
				"providers.tts.api_key: inline secrets are not allowed",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := strings.Replace(valid, tc.old, tc.new, 1)
			if src == valid {
				t.Fatalf("replacement %q did not apply", tc.old)
			}
			_, err := config.Parse([]byte(src))
			var ve *config.ValidationError
			if !errors.As(err, &ve) {
				t.Fatalf("err = %v, want a *ValidationError", err)
			}
			if len(ve.Problems) != len(tc.want) {
				t.Errorf("got %d problems, want %d:\n%v", len(ve.Problems), len(tc.want), err)
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error lacks %q:\n%v", w, err)
				}
			}
			if strings.Contains(err.Error(), "sk-inline-1234") {
				t.Errorf("error leaks the inline secret:\n%v", err)
			}
		})
	}
}

func TestDecodeErrors(t *testing.T) {
	for _, tc := range []struct {
		name, src, want string
	}{
		{"unknown field", valid + "listen: tcp\n", "field listen not found"},
		{"wrong type", strings.Replace(valid, "sample_rate: 24000", "sample_rate: fast", 1), "line "},
		{"unknown secret field", strings.Replace(valid, "kind: fake\n  tts:", "kind: fake\n    api_key: {vault: x}\n  tts:", 1), "field vault not found"},
		{"two documents", valid + "---\nagent: x\n", "more than one YAML document"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := config.Parse([]byte(tc.src))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestResolveSecrets(t *testing.T) {
	file := filepath.Join(t.TempDir(), "tts.key")
	if err := os.WriteFile(file, []byte("tts-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	src := strings.Replace(valid, "kind: fake\n  tts:", "kind: fake\n    api_key: {env: SORANA_TEST_ASR_KEY}\n  tts:", 1)
	src = strings.Replace(src, "sample_rate: 24000", "sample_rate: 24000\n    api_key: {file: "+file+"}", 1)
	c, err := config.Parse([]byte(src))
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("SORANA_TEST_ASR_KEY", "")
	err = c.ResolveSecrets()
	if err == nil || !strings.Contains(err.Error(), "providers.asr.api_key: environment variable SORANA_TEST_ASR_KEY is not set") {
		t.Fatalf("err = %v, want the unset variable reported", err)
	}

	t.Setenv("SORANA_TEST_ASR_KEY", "asr-secret")
	if err := c.ResolveSecrets(); err != nil {
		t.Fatal(err)
	}
	s, err := c.Providers.TTS.APIKey.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	if s.Reveal() != "tts-secret" {
		t.Errorf("Reveal() = %q, want the file's value without its newline", s.Reveal())
	}
}

func TestDumpRedactsSecrets(t *testing.T) {
	t.Setenv("SORANA_TEST_ASR_KEY", "asr-secret-value")
	src := strings.Replace(valid, "kind: fake\n  tts:", "kind: fake\n    api_key: {env: SORANA_TEST_ASR_KEY}\n  tts:", 1)
	c, err := config.Parse([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	if err := c.Dump(&b); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	if strings.Contains(out, "asr-secret-value") {
		t.Fatalf("dump leaks the secret:\n%s", out)
	}
	if !strings.Contains(out, "api_key: {env: SORANA_TEST_ASR_KEY} # value redacted") {
		t.Errorf("dump lacks the redacted reference:\n%s", out)
	}
	// The dump is itself a valid config.
	if _, err := config.Parse(b.Bytes()); err != nil {
		t.Errorf("dump does not parse back: %v\n%s", err, out)
	}
}

func TestSecretNeverPrints(t *testing.T) {
	t.Setenv("SORANA_TEST_ASR_KEY", "asr-secret-value")
	s, err := config.SecretRef{Env: "SORANA_TEST_ASR_KEY"}.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	slog.New(slog.NewTextHandler(&logs, nil)).Info("x", "key", s)
	j, _ := json.Marshal(struct{ Key config.Secret }{s})
	for _, out := range []string{
		fmt.Sprint(s), fmt.Sprintf("%v %+v %#v %s %q %x", s, s, s, s, s, s),
		fmt.Sprintf("%+v", struct{ Key config.Secret }{s}), logs.String(), string(j),
	} {
		if strings.Contains(out, "asr-secret-value") || !strings.Contains(out, config.Redacted) {
			t.Errorf("printed as %q", out)
		}
	}
}
