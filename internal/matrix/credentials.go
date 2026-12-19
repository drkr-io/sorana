package matrix

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"maunium.net/go/mautrix/id"
)

// Credentials are what the device needs to run: its access token, device
// ID and the crypto store's pickle key. They live in a 0600 file written
// by `sorana matrix login`. Printing or logging Credentials shows only the
// user and device.
type Credentials struct {
	Homeserver  string      `json:"homeserver"`
	UserID      id.UserID   `json:"user_id"`
	DeviceID    id.DeviceID `json:"device_id"`
	AccessToken string      `json:"access_token"`
	// PickleKey encrypts the Olm account and sessions in the crypto
	// store; it must stay the same for the store's lifetime.
	PickleKey []byte `json:"pickle_key"`
}

// String names the device without its secrets.
func (c Credentials) String() string { return fmt.Sprintf("%s device %s", c.UserID, c.DeviceID) }

// GoString names the device without its secrets, so %#v is safe too.
func (c Credentials) GoString() string { return c.String() }

// LogValue names the device without its secrets.
func (c Credentials) LogValue() slog.Value {
	return slog.GroupValue(slog.String("user_id", string(c.UserID)), slog.String("device_id", string(c.DeviceID)))
}

func (c *Credentials) validate() error {
	switch {
	case c.Homeserver == "", c.UserID == "", c.DeviceID == "", c.AccessToken == "":
		return errors.New("homeserver, user_id, device_id and access_token are required")
	case len(c.PickleKey) == 0:
		return errors.New("pickle_key is required")
	}
	return nil
}

// WriteCredentials writes c to path with mode 0600, atomically: a reader
// sees either the old file or the complete new one, never a partial
// write.
func WriteCredentials(path string, c *Credentials) (err error) {
	if err := c.validate(); err != nil {
		return fmt.Errorf("credentials: %w", err)
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	// CreateTemp creates the file 0600.
	f, err := os.CreateTemp(dir, ".credentials-*.tmp")
	if err != nil {
		return fmt.Errorf("credentials: %w", err)
	}
	tmp := f.Name()
	defer func() {
		if err != nil {
			_ = os.Remove(tmp)
		}
	}()
	_, err = f.Write(append(b, '\n'))
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("credentials: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("credentials: %w", err)
	}
	return syncDir(dir)
}

// syncDir makes a rename in dir durable.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("credentials: %w", err)
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("credentials: sync %s: %w", dir, err)
	}
	return nil
}

// ReadCredentials reads the credentials file at path. It refuses a file
// that group or others can access.
func ReadCredentials(path string) (*Credentials, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("credentials: %w", err)
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("credentials: %w", err)
	}
	if perm := st.Mode().Perm(); perm&0o077 != 0 {
		return nil, fmt.Errorf("credentials: %s has mode %04o; it must not be accessible to group or others (chmod 600)", path, perm)
	}
	var c Credentials
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("credentials %s: %w", path, err)
	}
	if err := c.validate(); err != nil {
		return nil, fmt.Errorf("credentials %s: %w", path, err)
	}
	return &c, nil
}
