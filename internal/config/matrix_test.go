package config_test

import (
	"errors"
	"strings"
	"testing"

	"drkr.io/sorana/internal/config"
)

const matrixSection = `
matrix:
  homeserver: https://matrix.example.org
  user_id: "@assistant:example.org"
  data_dir: /var/lib/sorana/matrix
  password: {env: SORANA_MATRIX_PASSWORD}
`

func TestMatrixSection(t *testing.T) {
	c, err := config.Parse([]byte(valid))
	if err != nil {
		t.Fatal(err)
	}
	if c.Matrix != nil {
		t.Fatalf("matrix = %+v, want nil: the adapter is off by default", c.Matrix)
	}

	c, err = config.Parse([]byte(valid + matrixSection))
	if err != nil {
		t.Fatal(err)
	}
	m := c.Matrix
	if m.DeviceName != config.DefaultMatrixDeviceName {
		t.Errorf("device_name = %q, want the default %q", m.DeviceName, config.DefaultMatrixDeviceName)
	}
	if got, want := m.CredentialsPath(), "/var/lib/sorana/matrix/credentials.json"; got != want {
		t.Errorf("CredentialsPath() = %q, want %q", got, want)
	}
	if got, want := m.CryptoStorePath(), "/var/lib/sorana/matrix/crypto.db"; got != want {
		t.Errorf("CryptoStorePath() = %q, want %q", got, want)
	}

	// The login password is for `sorana matrix login` only; the daemon
	// must start without it.
	t.Setenv("SORANA_MATRIX_PASSWORD", "")
	if err := c.ResolveSecrets(); err != nil {
		t.Errorf("ResolveSecrets() = %v, want the unset login password ignored", err)
	}
}

func TestInvalidMatrixSection(t *testing.T) {
	for _, tc := range []struct {
		name, old, new string
		want           []string
	}{
		{
			name: "homeserver not a URL",
			old:  "https://matrix.example.org", new: "matrix.example.org",
			want: []string{`matrix.homeserver: "matrix.example.org" is not an http or https URL`},
		},
		{
			name: "user id without server",
			old:  `"@assistant:example.org"`, new: `"@assistant"`,
			want: []string{`matrix.user_id: "@assistant" is not a Matrix user ID`},
		},
		{
			name: "user id without sigil",
			old:  `"@assistant:example.org"`, new: `"assistant:example.org"`,
			want: []string{`matrix.user_id: "assistant:example.org" is not a Matrix user ID`},
		},
		{
			name: "relative data dir",
			old:  "/var/lib/sorana/matrix", new: "matrix",
			want: []string{`matrix.data_dir: "matrix" is not an absolute path`},
		},
		{
			name: "missing data dir",
			old:  "  data_dir: /var/lib/sorana/matrix\n", new: "",
			want: []string{"matrix.data_dir: required"},
		},
		{
			name: "inline password",
			old:  "{env: SORANA_MATRIX_PASSWORD}", new: "hunter2-inline",
			want: []string{"matrix.password: inline secrets are not allowed"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := strings.Replace(valid+matrixSection, tc.old, tc.new, 1)
			if src == valid+matrixSection {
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
			if strings.Contains(err.Error(), "hunter2-inline") {
				t.Errorf("error leaks the inline password:\n%v", err)
			}
		})
	}
}
