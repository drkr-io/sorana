package config_test

import (
	"errors"
	"strings"
	"testing"

	"drkr.io/sorana/internal/config"
)

func TestRemoteListener(t *testing.T) {
	const tlsFiles = "  tls: {cert_file: /etc/sorana/server.pem, key_file: /etc/sorana/server-key.pem, client_ca_file: /etc/sorana/ca.pem}\n"
	for _, tc := range []struct {
		name   string
		remote string
		// want lists "path: message fragment" problems; none means valid.
		want []string
	}{
		{name: "mtls", remote: "remote:\n  address: 0.0.0.0:7443\n" + tlsFiles},
		{
			name:   "plaintext",
			remote: "remote:\n  address: 127.0.0.1:7443\n",
			want:   []string{"remote.tls: required: a plaintext TCP listener is not allowed"},
		},
		{
			name:   "missing key",
			remote: "remote:\n  address: 127.0.0.1:7443\n  tls: {cert_file: /s.pem, client_ca_file: /ca.pem}\n",
			want:   []string{"remote.tls.key_file: required: a plaintext TCP listener is not allowed"},
		},
		{
			name:   "no port",
			remote: "remote:\n  address: localhost\n" + tlsFiles,
			want:   []string{`remote.address: "localhost" is not a host:port address`},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := config.Parse([]byte(valid + tc.remote))
			if len(tc.want) == 0 {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			var verr *config.ValidationError
			if !errors.As(err, &verr) {
				t.Fatalf("err = %v, want a *ValidationError", err)
			}
			if len(verr.Problems) != len(tc.want) {
				t.Errorf("problems = %v, want %d", verr.Problems, len(tc.want))
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("err = %v, want %q", err, w)
				}
			}
		})
	}
}
