package matrix

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"os"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/crypto"
	"maunium.net/go/mautrix/crypto/cryptohelper"
	"maunium.net/go/mautrix/crypto/ssss"
	"maunium.net/go/mautrix/id"
)

// Provisioning errors a caller may want to tell apart.
var (
	// ErrProvisioned means a credentials file or crypto store already
	// exists. Provisioning again would orphan the existing device.
	ErrProvisioned = errors.New("matrix device already provisioned")
	// ErrNoCrossSigning means the user has no published cross-signing
	// keys. Provisioning never creates them, because that would reset
	// cross-signing for every other device of the user.
	ErrNoCrossSigning = errors.New("the user has no cross-signing keys; set up cross-signing and recovery in a Matrix client first")
	// ErrCrossSigningMismatch means the cross-signing keys in secret
	// storage are not the ones the homeserver publishes, so signing with
	// them would not verify the device.
	ErrCrossSigningMismatch = errors.New("the cross-signing keys in secret storage do not match the published ones; fix recovery in a Matrix client first")
)

// pickleKeySize is the length of a new crypto store pickle key.
const pickleKeySize = 32

// Login authenticates the new device. Exactly one field is set.
type Login struct {
	// Password logs in with m.login.password.
	Password string
	// Token logs in with m.login.token, the one-time token an SSO login
	// hands back.
	Token string
}

// ProvisionOptions configure Provision.
type ProvisionOptions struct {
	// Homeserver is the client-server API base URL.
	Homeserver string
	// UserID is the assistant's user. A login that yields another user
	// fails.
	UserID id.UserID
	// DeviceName is the new device's display name.
	DeviceName string
	Login      Login
	// RecoveryKey returns the user's recovery key (secret storage key).
	// It is called once, after login, and its value is never stored.
	RecoveryKey func() (string, error)
	// DataDir holds the store and credentials; it is created 0700.
	DataDir string
	// StorePath is the crypto store in DataDir; it must not exist yet.
	StorePath string
	// CredentialsPath is the credentials file in DataDir; it must not
	// exist yet.
	CredentialsPath string
	// HTTPClient is the client for homeserver requests; nil uses
	// mautrix's default.
	HTTPClient *http.Client
}

// Provision logs in a new device of the assistant's user, sets up its
// crypto store, verifies it with the recovery key and writes its
// credentials file.
//
// The device is verified by importing the cross-signing keys from secret
// storage, checking them against the keys the homeserver publishes and
// signing the device with the self-signing key. Provision never creates,
// uploads or replaces cross-signing keys, and never writes secret storage.
//
// The credentials file is written last, so its presence means the device
// is fully provisioned. On any failure after login, Provision logs the
// device out and removes the crypto store, so it can simply be retried.
func Provision(ctx context.Context, o ProvisionOptions) (_ *Credentials, err error) {
	if (o.Login.Password == "") == (o.Login.Token == "") {
		return nil, errors.New("matrix login: set exactly one of a password and a login token")
	}
	if o.StorePath == "" || o.CredentialsPath == "" || o.DataDir == "" || o.RecoveryKey == nil {
		return nil, errors.New("matrix login: data dir, store path, credentials path and recovery key are required")
	}
	for _, p := range []string{o.CredentialsPath, o.StorePath} {
		if _, err := os.Lstat(p); err == nil {
			return nil, fmt.Errorf("%w: %s exists; to replace the device, log it out in a Matrix client and delete %s and %s",
				ErrProvisioned, p, o.CredentialsPath, o.StorePath)
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("matrix login: %w", err)
		}
	}
	if err := os.MkdirAll(o.DataDir, 0o700); err != nil {
		return nil, fmt.Errorf("matrix login: %w", err)
	}

	cli, err := mautrix.NewClient(o.Homeserver, "", "")
	if err != nil {
		return nil, fmt.Errorf("matrix login: %w", err)
	}
	if o.HTTPClient != nil {
		cli.Client = o.HTTPClient
	}
	req := &mautrix.ReqLogin{
		InitialDeviceDisplayName: o.DeviceName,
		StoreCredentials:         true,
	}
	if o.Login.Token != "" {
		req.Type, req.Token = mautrix.AuthTypeToken, o.Login.Token
	} else {
		req.Type, req.Password = mautrix.AuthTypePassword, o.Login.Password
		req.Identifier = mautrix.UserIdentifier{Type: mautrix.IdentifierTypeUser, User: string(o.UserID)}
	}
	if _, err := cli.Login(ctx, req); err != nil {
		return nil, fmt.Errorf("matrix login: %w", err)
	}

	var ch *cryptohelper.CryptoHelper
	defer func() {
		if err == nil {
			return
		}
		// Undo the login so a retry starts clean: the device must not
		// stay behind unverified, and the store belongs to it alone.
		cleanup := context.WithoutCancel(ctx)
		if ch != nil {
			err = errors.Join(err, ch.Close())
		}
		if _, lerr := cli.Logout(cleanup); lerr != nil {
			err = errors.Join(err, fmt.Errorf("logging out device %s: %w", cli.DeviceID, lerr))
		}
		err = errors.Join(err, removeStore(o.StorePath))
	}()
	if cli.UserID != o.UserID {
		return nil, fmt.Errorf("matrix login: logged in as %s, not the configured %s", cli.UserID, o.UserID)
	}

	pickleKey := make([]byte, pickleKeySize)
	if _, err := rand.Read(pickleKey); err != nil {
		return nil, err
	}
	db, err := OpenStore(o.StorePath)
	if err != nil {
		return nil, err
	}
	ch, err = cryptohelper.NewCryptoHelper(cli, pickleKey, db)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("crypto store: %w", err), db.Close())
	}
	// Init upgrades the store, creates the Olm account and uploads the
	// device keys.
	if err := ch.Init(ctx); err != nil {
		return nil, fmt.Errorf("crypto store: %w", err)
	}
	if err := selfVerify(ctx, cli, ch.Machine(), o.RecoveryKey); err != nil {
		return nil, err
	}
	c := &Credentials{
		Homeserver:  o.Homeserver,
		UserID:      cli.UserID,
		DeviceID:    cli.DeviceID,
		AccessToken: cli.AccessToken,
		PickleKey:   pickleKey,
	}
	cerr := ch.Close()
	ch = nil
	if cerr != nil {
		return nil, fmt.Errorf("crypto store: %w", cerr)
	}
	if err := WriteCredentials(o.CredentialsPath, c); err != nil {
		return nil, err
	}
	return c, nil
}

// selfVerify cross-signs the machine's device with the self-signing key
// from secret storage, after checking that the stored keys are the
// published ones. It never generates or uploads cross-signing keys.
func selfVerify(ctx context.Context, cli *mautrix.Client, mach *crypto.OlmMachine, recoveryKey func() (string, error)) error {
	published, err := publishedCrossSigning(ctx, cli)
	if err != nil {
		return err
	}
	keyID, keyData, err := mach.SSSS.GetDefaultKeyData(ctx)
	if err != nil {
		return fmt.Errorf("reading the secret storage key: %w (set up recovery in a Matrix client first)", err)
	}
	rk, err := recoveryKey()
	if err != nil {
		return fmt.Errorf("recovery key: %w", err)
	}
	key, err := keyData.VerifyRecoveryKey(keyID, rk)
	// An unverifiable key has no check value; decrypting the
	// cross-signing keys and comparing them with the published ones
	// below still proves it right.
	if err != nil && !errors.Is(err, ssss.ErrUnverifiableKey) {
		return fmt.Errorf("recovery key: %w", err)
	}
	if err := mach.FetchCrossSigningKeysFromSSSS(ctx, key); err != nil {
		return fmt.Errorf("reading cross-signing keys from secret storage: %w", err)
	}
	if got := mach.CrossSigningKeys.PublicKeys(); *got != *published {
		mach.CrossSigningKeys = nil
		return ErrCrossSigningMismatch
	}
	own := mach.OwnIdentity()
	if err := mach.SignOwnDevice(ctx, own); err != nil {
		return fmt.Errorf("cross-signing the device: %w", err)
	}
	if err := mach.SignOwnMasterKey(ctx); err != nil {
		return fmt.Errorf("signing the master key: %w", err)
	}
	return checkDeviceSigned(ctx, cli, published.SelfSigningKey)
}

// publishedCrossSigning returns the user's cross-signing public keys as
// the homeserver publishes them.
func publishedCrossSigning(ctx context.Context, cli *mautrix.Client) (*crypto.CrossSigningPublicKeysCache, error) {
	resp, err := cli.QueryKeys(ctx, &mautrix.ReqQueryKeys{
		DeviceKeys: mautrix.DeviceKeysRequest{cli.UserID: mautrix.DeviceIDList{cli.DeviceID}},
	})
	if err != nil {
		return nil, fmt.Errorf("querying cross-signing keys: %w", err)
	}
	master, ok1 := resp.MasterKeys[cli.UserID]
	self, ok2 := resp.SelfSigningKeys[cli.UserID]
	user, ok3 := resp.UserSigningKeys[cli.UserID]
	if !ok1 || !ok2 || !ok3 {
		return nil, ErrNoCrossSigning
	}
	return &crypto.CrossSigningPublicKeysCache{
		MasterKey:      master.FirstKey(),
		SelfSigningKey: self.FirstKey(),
		UserSigningKey: user.FirstKey(),
	}, nil
}

// checkDeviceSigned confirms that the homeserver now publishes the
// device's keys with a signature by the self-signing key.
func checkDeviceSigned(ctx context.Context, cli *mautrix.Client, selfSigning id.Ed25519) error {
	resp, err := cli.QueryKeys(ctx, &mautrix.ReqQueryKeys{
		DeviceKeys: mautrix.DeviceKeysRequest{cli.UserID: mautrix.DeviceIDList{cli.DeviceID}},
	})
	if err != nil {
		return fmt.Errorf("checking the device signature: %w", err)
	}
	dev, ok := resp.DeviceKeys[cli.UserID][cli.DeviceID]
	if !ok || dev.Signatures[cli.UserID][id.NewKeyID(id.KeyAlgorithmEd25519, selfSigning.String())] == "" {
		return fmt.Errorf("the homeserver does not show device %s as cross-signed", cli.DeviceID)
	}
	return nil
}
