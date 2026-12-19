package matrix_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/crypto/cryptohelper"
	"maunium.net/go/mautrix/id"

	"drkr.io/sorana/internal/matrix"
)

// TestSynapseProvision provisions a device against a real homeserver. It
// is opt-in: set SORANA_TEST_SYNAPSE_URL, SORANA_TEST_SYNAPSE_USER and
// SORANA_TEST_SYNAPSE_PASSWORD for a throwaway account on a local
// Synapse. If the account has cross-signing, also set
// SORANA_TEST_SYNAPSE_RECOVERY_KEY; if it has none, the test sets it up
// from a separate bootstrap device first. Both devices are logged out at
// the end.
func TestSynapseProvision(t *testing.T) {
	hsURL := os.Getenv("SORANA_TEST_SYNAPSE_URL")
	user := id.UserID(os.Getenv("SORANA_TEST_SYNAPSE_USER"))
	password := os.Getenv("SORANA_TEST_SYNAPSE_PASSWORD")
	if hsURL == "" || user == "" || password == "" {
		t.Skip("set SORANA_TEST_SYNAPSE_URL, SORANA_TEST_SYNAPSE_USER and SORANA_TEST_SYNAPSE_PASSWORD to run against a local Synapse")
	}
	ctx := context.Background()
	rk := os.Getenv("SORANA_TEST_SYNAPSE_RECOVERY_KEY")
	if rk == "" {
		rk = bootstrapSynapse(t, hsURL, user, password)
	}

	dir := t.TempDir()
	c, err := matrix.Provision(ctx, matrix.ProvisionOptions{
		Homeserver:      hsURL,
		UserID:          user,
		DeviceName:      "Sorana integration test",
		Login:           matrix.Login{Password: password},
		RecoveryKey:     func() (string, error) { return rk, nil },
		DataDir:         dir,
		StorePath:       filepath.Join(dir, "crypto.db"),
		CredentialsPath: filepath.Join(dir, "credentials.json"),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cli, err := mautrix.NewClient(c.Homeserver, c.UserID, c.AccessToken)
		if err == nil {
			_, err = cli.Logout(context.Background())
		}
		if err != nil {
			t.Errorf("logging out %s: %v", c.DeviceID, err)
		}
	})
	if _, err := matrix.ReadCredentials(filepath.Join(dir, "credentials.json")); err != nil {
		t.Fatal(err)
	}
}

// bootstrapSynapse sets up cross-signing and secret storage on an account
// that has none, from a separate device, and returns the recovery key.
func bootstrapSynapse(t *testing.T, hsURL string, user id.UserID, password string) string {
	t.Helper()
	ctx := context.Background()
	cli, err := mautrix.NewClient(hsURL, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cli.Login(ctx, &mautrix.ReqLogin{
		Type:                     mautrix.AuthTypePassword,
		Identifier:               mautrix.UserIdentifier{Type: mautrix.IdentifierTypeUser, User: string(user)},
		Password:                 password,
		InitialDeviceDisplayName: "Sorana test bootstrap",
		StoreCredentials:         true,
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = cli.Logout(context.Background()) })
	keys, err := cli.QueryKeys(ctx, &mautrix.ReqQueryKeys{DeviceKeys: mautrix.DeviceKeysRequest{user: {}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := keys.MasterKeys[user]; ok {
		t.Fatal("the account already has cross-signing; set SORANA_TEST_SYNAPSE_RECOVERY_KEY (the test never resets cross-signing)")
	}
	db, err := matrix.OpenStore(filepath.Join(t.TempDir(), "bootstrap.db"))
	if err != nil {
		t.Fatal(err)
	}
	ch, err := cryptohelper.NewCryptoHelper(cli, []byte("bootstrap pickle key"), db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ch.Close() })
	if err := ch.Init(ctx); err != nil {
		t.Fatal(err)
	}
	rk, _, err := ch.Machine().GenerateAndUploadCrossSigningKeysWithPassword(ctx, password, "")
	if err != nil {
		t.Fatal(err)
	}
	return rk
}
