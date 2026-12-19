package matrix_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/crypto/cryptohelper"
	"maunium.net/go/mautrix/crypto/ssss"
	"maunium.net/go/mautrix/id"

	"drkr.io/sorana/internal/matrix"
	"drkr.io/sorana/internal/matrix/matrixtest"
)

func options(hs *matrixtest.Homeserver, dir, recoveryKey string) matrix.ProvisionOptions {
	return matrix.ProvisionOptions{
		Homeserver:      hs.URL,
		UserID:          matrixtest.UserID,
		DeviceName:      "Sorana test",
		Login:           matrix.Login{Password: matrixtest.Password},
		RecoveryKey:     func() (string, error) { return recoveryKey, nil },
		DataDir:         dir,
		StorePath:       filepath.Join(dir, "crypto.db"),
		CredentialsPath: filepath.Join(dir, "credentials.json"),
	}
}

func TestProvisionCrossSignsNewDevice(t *testing.T) {
	ctx := context.Background()
	hs := matrixtest.NewHomeserver(t)
	rk := hs.BootstrapCrossSigning(t)
	dir := filepath.Join(t.TempDir(), "matrix")
	o := options(hs, dir, rk)

	c, err := matrix.Provision(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if c.DeviceID == "" || c.DeviceID == "DEVICE1" {
		t.Fatalf("device = %q, want a new device beside the existing DEVICE1", c.DeviceID)
	}
	if !hs.LoggedIn(c.DeviceID) {
		t.Error("the new device is not logged in")
	}
	if got := hs.DeviceName(c.DeviceID); got != "Sorana test" {
		t.Errorf("device name = %q, want %q", got, "Sorana test")
	}
	if up, ss := hs.CrossSigningWrites(); up != 0 || ss != 0 {
		t.Errorf("provisioning wrote %d cross-signing key uploads and %d secret storage events; want none", up, ss)
	}

	// The user's existing device, which holds the cross-signing keys,
	// must now trust the new device through cross-signing.
	boot := hs.BootMachine()
	devs, err := boot.FetchKeys(ctx, []id.UserID{matrixtest.UserID}, true)
	if err != nil {
		t.Fatal(err)
	}
	dev := devs[matrixtest.UserID][c.DeviceID]
	if dev == nil {
		t.Fatalf("existing device cannot see %s", c.DeviceID)
	}
	if trust, err := boot.ResolveTrustContext(ctx, dev); err != nil || trust != id.TrustStateCrossSignedVerified {
		t.Errorf("trust of the new device = %v (%v), want %v", trust, err, id.TrustStateCrossSignedVerified)
	}

	// Files: 0600, and the recovery key in none of them.
	for _, name := range []string{"credentials.json", "crypto.db", "crypto.db-wal"} {
		p := filepath.Join(dir, name)
		st, err := os.Stat(p)
		if errors.Is(err, os.ErrNotExist) && name == "crypto.db-wal" {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if perm := st.Mode().Perm(); perm != 0o600 {
			t.Errorf("%s mode = %04o, want 0600", name, perm)
		}
	}
	if st, err := os.Stat(dir); err != nil || st.Mode().Perm() != 0o700 {
		t.Errorf("data dir mode = %v (%v), want 0700", st.Mode().Perm(), err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		for _, needle := range []string{rk, strings.ReplaceAll(rk, " ", "")} {
			if bytes.Contains(b, []byte(needle)) {
				t.Errorf("%s contains the recovery key", e.Name())
			}
		}
	}

	// The credentials file reopens the store as the same device.
	got, err := matrix.ReadCredentials(o.CredentialsPath)
	if err != nil {
		t.Fatal(err)
	}
	if got.DeviceID != c.DeviceID || got.AccessToken != c.AccessToken || !bytes.Equal(got.PickleKey, c.PickleKey) {
		t.Fatalf("credentials file = %v, want %v", got, c)
	}
	cli, err := mautrix.NewClient(got.Homeserver, got.UserID, got.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	cli.DeviceID = got.DeviceID
	db, err := matrix.OpenStore(o.StorePath)
	if err != nil {
		t.Fatal(err)
	}
	ch, err := cryptohelper.NewCryptoHelper(cli, got.PickleKey, db)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ch.Close() }()
	if err := ch.Init(ctx); err != nil {
		t.Fatalf("reopening the store: %v", err)
	}
	if ch.Machine().OwnIdentity().SigningKey != dev.SigningKey {
		t.Error("the reopened store holds a different device identity")
	}
}

func TestProvisionWithLoginToken(t *testing.T) {
	hs := matrixtest.NewHomeserver(t)
	o := options(hs, t.TempDir(), hs.BootstrapCrossSigning(t))
	o.Login = matrix.Login{Token: matrixtest.LoginToken}
	c, err := matrix.Provision(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if !hs.LoggedIn(c.DeviceID) {
		t.Error("device not logged in")
	}
}

// failedProvision checks the state a failed run must leave: the new
// device logged out, no store, no credentials and no cross-signing writes.
func failedProvision(t *testing.T, hs *matrixtest.Homeserver, o matrix.ProvisionOptions) error {
	t.Helper()
	_, err := matrix.Provision(context.Background(), o)
	if err == nil {
		t.Fatal("Provision succeeded")
	}
	if out := hs.LoggedOut(); len(out) != 1 || hs.LoggedIn(out[0]) {
		t.Errorf("logged out %v, want the new device logged out", out)
	}
	for _, p := range []string{o.StorePath, o.StorePath + "-wal", o.StorePath + "-shm", o.CredentialsPath} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s left behind (%v)", filepath.Base(p), err)
		}
	}
	if up, ss := hs.CrossSigningWrites(); up != 0 || ss != 0 {
		t.Errorf("%d cross-signing key uploads and %d secret storage writes; want none", up, ss)
	}
	return err
}

func TestProvisionWrongRecoveryKey(t *testing.T) {
	hs := matrixtest.NewHomeserver(t)
	hs.BootstrapCrossSigning(t)
	other, err := ssss.NewKey("")
	if err != nil {
		t.Fatal(err)
	}
	err = failedProvision(t, hs, options(hs, t.TempDir(), other.RecoveryKey()))
	if !errors.Is(err, ssss.ErrIncorrectSSSSKey) {
		t.Errorf("err = %v, want %v", err, ssss.ErrIncorrectSSSSKey)
	}
}

func TestProvisionNeverCreatesCrossSigning(t *testing.T) {
	hs := matrixtest.NewHomeserver(t)
	o := options(hs, t.TempDir(), "")
	o.RecoveryKey = func() (string, error) {
		t.Error("asked for a recovery key although the user has no cross-signing")
		return "", errors.New("unexpected")
	}
	if err := failedProvision(t, hs, o); !errors.Is(err, matrix.ErrNoCrossSigning) {
		t.Errorf("err = %v, want %v", err, matrix.ErrNoCrossSigning)
	}
}

func TestProvisionRejectsStaleSecretStorage(t *testing.T) {
	hs := matrixtest.NewHomeserver(t)
	rk := hs.BootstrapCrossSigning(t)
	hs.ReplaceCrossSigning(t)
	if err := failedProvision(t, hs, options(hs, t.TempDir(), rk)); !errors.Is(err, matrix.ErrCrossSigningMismatch) {
		t.Errorf("err = %v, want %v", err, matrix.ErrCrossSigningMismatch)
	}
}

func TestProvisionRejectsOtherUser(t *testing.T) {
	hs := matrixtest.NewHomeserver(t)
	o := options(hs, t.TempDir(), hs.BootstrapCrossSigning(t))
	o.Login = matrix.Login{Token: matrixtest.LoginToken}
	o.UserID = "@someone:example.org"
	if err := failedProvision(t, hs, o); !strings.Contains(err.Error(), "not the configured @someone:example.org") {
		t.Errorf("err = %v, want a user mismatch", err)
	}
}

func TestProvisionBadPassword(t *testing.T) {
	hs := matrixtest.NewHomeserver(t)
	o := options(hs, t.TempDir(), hs.BootstrapCrossSigning(t))
	o.Login.Password = "wrong"
	_, err := matrix.Provision(context.Background(), o)
	if !errors.Is(err, mautrix.MForbidden) {
		t.Errorf("err = %v, want M_FORBIDDEN", err)
	}
	if _, err := os.Stat(o.StorePath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("crypto store created after a failed login (%v)", err)
	}
}

func TestProvisionRefusesExistingDevice(t *testing.T) {
	for _, name := range []string{"credentials.json", "crypto.db"} {
		t.Run(name, func(t *testing.T) {
			hs := matrixtest.NewHomeserver(t)
			o := options(hs, t.TempDir(), "unused")
			if err := os.WriteFile(filepath.Join(o.DataDir, name), []byte("{}"), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := matrix.Provision(context.Background(), o)
			if !errors.Is(err, matrix.ErrProvisioned) {
				t.Errorf("err = %v, want %v", err, matrix.ErrProvisioned)
			}
			if hs.LoggedIn("DEVICE1") {
				t.Error("logged in a device although one is provisioned")
			}
		})
	}
}
