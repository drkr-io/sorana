package matrix_test

import (
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"drkr.io/sorana/internal/matrix"
)

func testCredentials(token string) *matrix.Credentials {
	return &matrix.Credentials{
		Homeserver:  "https://matrix.example.org",
		UserID:      "@assistant:example.org",
		DeviceID:    "SORANA",
		AccessToken: token,
		PickleKey:   []byte("pickle-key-secret"),
	}
}

func TestWriteCredentialsIs0600AndAtomic(t *testing.T) {
	// A permissive umask must not widen the file.
	old := syscall.Umask(0)
	t.Cleanup(func() { syscall.Umask(old) })

	dir := t.TempDir()
	path := filepath.Join(dir, "credentials.json")
	for _, token := range []string{"first-token", "second-token"} {
		if err := matrix.WriteCredentials(path, testCredentials(token)); err != nil {
			t.Fatal(err)
		}
		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if perm := st.Mode().Perm(); perm != 0o600 {
			t.Fatalf("mode = %04o, want 0600", perm)
		}
		got, err := matrix.ReadCredentials(path)
		if err != nil {
			t.Fatal(err)
		}
		if got.AccessToken != token || !bytes.Equal(got.PickleKey, []byte("pickle-key-secret")) {
			t.Fatalf("read back token %q, want %q", got.AccessToken, token)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Errorf("dir holds %d entries, want only the credentials file (no temp files)", len(entries))
	}
}

func TestReadCredentialsRejectsLoosePermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "credentials.json")
	if err := matrix.WriteCredentials(path, testCredentials("t")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := matrix.ReadCredentials(path); err == nil || !strings.Contains(err.Error(), "mode 0640") {
		t.Errorf("err = %v, want the loose mode reported", err)
	}
}

func TestCredentialsNeverPrintSecrets(t *testing.T) {
	c := testCredentials("syt_secret_token")
	var logs bytes.Buffer
	slog.New(slog.NewJSONHandler(&logs, nil)).Info("x", "creds", *c, "ptr", c)
	out := fmt.Sprintf("%v %+v %#v %s %v", *c, *c, *c, c, c) + logs.String()
	for _, secret := range []string{"syt_secret_token", "pickle-key-secret", "cGlja2xl"} {
		if strings.Contains(out, secret) {
			t.Errorf("output leaks %q: %s", secret, out)
		}
	}
	if !strings.Contains(out, "SORANA") {
		t.Errorf("output lacks the device ID: %s", out)
	}
}
