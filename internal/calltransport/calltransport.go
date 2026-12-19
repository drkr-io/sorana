// Package calltransport declares what the daemon needs from a call's media
// connections beyond the public transport.Transport: replaceable
// encryption keys and connection lifetime.
package calltransport

import (
	"fmt"
	"log/slog"

	"drkr.io/sorana/internal/redact"
	"drkr.io/sorana/transport"
)

// Key is one raw media encryption key of a call: the key with index Index
// in the key ring of the participant identity Identity.
type Key struct {
	Identity string
	Index    uint32
	// Secret is raw key material, never logged.
	Secret []byte
}

// String prints the key's index only: the identity is an identifier and
// the key material is secret.
func (k Key) String() string {
	return fmt.Sprintf("MediaKey{index: %d, secret: %s}", k.Index, redact.Placeholder)
}

// Format prints String for every verb, so %+v and %#v are redacted too.
func (k Key) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte(k.String())) }

// LogValue logs the key's index only.
func (k Key) LogValue() slog.Value {
	return slog.GroupValue(slog.Uint64("index", uint64(k.Index)), slog.String("secret", redact.Placeholder))
}

// Keyed is a Transport whose media keys an Integration replaces mid-call.
type Keyed interface {
	transport.Transport
	// UpdateKeys replaces the call's key set.
	UpdateKeys(keys []Key) error
}

// Connected is a Transport that holds connections to media servers.
type Connected interface {
	transport.Transport
	// Done is closed once the transport has stopped. Err is then nil if it
	// was told to stop, or says why it lost the call on its own.
	Done() <-chan struct{}
	Err() error
	// Close leaves the call and waits for the transport's goroutines.
	Close() error
}
