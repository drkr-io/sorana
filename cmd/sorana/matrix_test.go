package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"drkr.io/sorana/internal/matrix"
	"drkr.io/sorana/internal/matrix/matrixtest"
)

func matrixConfig(t *testing.T, hsURL, dataDir, extra string) string {
	t.Helper()
	return writeConfig(t, testConfig+`
matrix:
  homeserver: `+hsURL+`
  user_id: "`+string(matrixtest.UserID)+`"
  data_dir: `+dataDir+`
`+extra)
}

func TestMatrixLoginFromStdin(t *testing.T) {
	hs := matrixtest.NewHomeserver(t)
	rk := hs.BootstrapCrossSigning(t)
	dataDir := filepath.Join(t.TempDir(), "matrix")
	path := matrixConfig(t, hs.URL, dataDir, "")

	var stdout, stderr bytes.Buffer
	stdin := strings.NewReader(matrixtest.Password + "\n" + rk + "\n")
	if err := matrixLogin(t.Context(), []string{"-config", path}, stdin, &stdout, &stderr); err != nil {
		t.Fatalf("matrix login: %v\nstderr: %s", err, stderr.String())
	}
	c, err := matrix.ReadCredentials(filepath.Join(dataDir, "credentials.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), string(c.DeviceID)) {
		t.Errorf("stdout %q does not name device %s", stdout.String(), c.DeviceID)
	}
	if got := hs.DeviceName(c.DeviceID); got != "Sorana" {
		t.Errorf("device name = %q, want the default Sorana", got)
	}
	out := stdout.String() + stderr.String()
	for _, secret := range []string{matrixtest.Password, rk, c.AccessToken} {
		if strings.Contains(out, secret) {
			t.Errorf("output leaks a secret: %s", out)
		}
	}
}

func TestMatrixLoginPasswordRefAndSSO(t *testing.T) {
	hs := matrixtest.NewHomeserver(t)
	rk := hs.BootstrapCrossSigning(t)

	// matrix.password resolves the password; stdin carries only the
	// recovery key.
	t.Setenv("SORANA_TEST_MATRIX_PASSWORD", matrixtest.Password)
	dir := filepath.Join(t.TempDir(), "pw")
	path := matrixConfig(t, hs.URL, dir, "  password: {env: SORANA_TEST_MATRIX_PASSWORD}\n")
	var out bytes.Buffer
	if err := matrixLogin(t.Context(), []string{"-config", path}, strings.NewReader(rk+"\n"), &out, &out); err != nil {
		t.Fatalf("password ref: %v\n%s", err, out.String())
	}

	// -sso prints the redirect URL and reads the login token.
	dir = filepath.Join(t.TempDir(), "sso")
	path = matrixConfig(t, hs.URL, dir, "")
	var stderr bytes.Buffer
	stdin := strings.NewReader(matrixtest.LoginToken + "\n" + rk + "\n")
	if err := matrixLogin(t.Context(), []string{"-config", path, "-sso"}, stdin, &out, &stderr); err != nil {
		t.Fatalf("sso: %v\n%s", err, stderr.String())
	}
	if want := hs.URL + "/_matrix/client/v3/login/sso/redirect?redirectUrl=http%3A%2F%2Flocalhost%2F"; !strings.Contains(stderr.String(), want) {
		t.Errorf("stderr %q lacks the SSO URL %q", stderr.String(), want)
	}
	if _, err := os.Stat(filepath.Join(dir, "credentials.json")); err != nil {
		t.Error(err)
	}
}

func TestMatrixLoginErrors(t *testing.T) {
	code, _, stderr := runCLI(t, "matrix", "login", "-config", writeConfig(t, testConfig))
	if code != 1 || !strings.Contains(stderr, "no matrix section") {
		t.Errorf("no section: exit %d, stderr %q", code, stderr)
	}

	hs := matrixtest.NewHomeserver(t)
	hs.BootstrapCrossSigning(t)
	path := matrixConfig(t, hs.URL, t.TempDir(), "")
	var out bytes.Buffer
	err := matrixLogin(t.Context(), []string{"-config", path}, strings.NewReader(matrixtest.Password+"\n"), &out, &out)
	if err == nil || !strings.Contains(err.Error(), "reading recovery key from stdin") {
		t.Errorf("missing recovery key: err = %v", err)
	}
	if len(hs.LoggedOut()) != 1 {
		t.Errorf("logged out %v, want the abandoned device", hs.LoggedOut())
	}
}
