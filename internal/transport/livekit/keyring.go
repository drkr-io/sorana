package livekit

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"errors"
	"fmt"
	"sync"

	lksdk "github.com/livekit/server-sdk-go/v2"
)

// keyRingSize is the number of key slots per participant identity. MatrixRTC
// numbers keys 0 to 255, and Element Call sizes its JS key ring to match.
const keyRingSize = 256

// errNoKey means a frame needs a key that is not installed, or no key is
// active for sending. Media without a key is dropped: silence, never
// plaintext.
var errNoKey = errors.New("livekit: no media key")

// deriveKey turns a raw secret into an AES-128-GCM frame key: HKDF-SHA256
// with salt "LKFrameEncryptionKey" and 128 zero bytes of info, as the JS SDK
// derives it.
func deriveKey(secret []byte) ([]byte, error) {
	if len(secret) == 0 {
		return nil, errors.New("livekit: empty media key")
	}
	return lksdk.DeriveKeyFromBytes(secret)
}

// keyring holds one participant identity's frame keys. It is the SDK's
// KeyProvider: GetKey serves the KID a received frame names, and
// CurrentKeyIndex the key sent frames use. Installing a key and making it
// current are separate steps, so a key can be handed to receivers before
// anything is encrypted with it.
type keyring struct {
	mu   sync.RWMutex
	keys [keyRingSize][]byte // derived keys; nil is an empty slot
	cur  uint32
	// active is set while keys[cur] is the key to send with.
	active bool
	// gen counts changes, so the encryptor notices a replaced key.
	gen uint64
}

// GetKey returns the key at index i.
func (k *keyring) GetKey(i uint32) ([]byte, error) {
	k.mu.RLock()
	defer k.mu.RUnlock()
	if i >= keyRingSize || k.keys[i] == nil {
		return nil, fmt.Errorf("%w at index %d", errNoKey, i)
	}
	return k.keys[i], nil
}

// CurrentKeyIndex returns the index frames are sent with.
func (k *keyring) CurrentKeyIndex() uint32 {
	k.mu.RLock()
	defer k.mu.RUnlock()
	return k.cur
}

// current returns the active key, if there is one.
func (k *keyring) current() (idx uint32, key []byte, gen uint64, ok bool) {
	k.mu.RLock()
	defer k.mu.RUnlock()
	if !k.active {
		return 0, nil, k.gen, false
	}
	return k.cur, k.keys[k.cur], k.gen, true
}

// has reports whether index i holds key.
func (k *keyring) has(i uint32, key []byte) bool {
	k.mu.RLock()
	defer k.mu.RUnlock()
	return i < keyRingSize && k.keys[i] != nil && bytes.Equal(k.keys[i], key)
}

// install stores a derived key at index i without using it.
func (k *keyring) install(i uint32, key []byte) {
	k.mu.Lock()
	k.keys[i] = key
	k.gen++
	k.mu.Unlock()
}

// activate makes the key at index i the one frames are sent with.
func (k *keyring) activate(i uint32) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if i >= keyRingSize || k.keys[i] == nil {
		return fmt.Errorf("%w at index %d", errNoKey, i)
	}
	k.cur, k.active = i, true
	k.gen++
	return nil
}

// replace makes keys the ring's whole content. If keep is set, the active
// key stays installed even when keys lack it. Removing the active key
// deactivates the ring.
func (k *keyring) replace(keys map[uint32][]byte, keep bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	for i := range k.keys {
		key, ok := keys[uint32(i)]
		switch {
		case ok:
			k.keys[i] = key
		case keep && k.active && uint32(i) == k.cur:
		default:
			k.keys[i] = nil
		}
	}
	if k.active && k.keys[k.cur] == nil {
		k.active = false
	}
	k.gen++
}

// frameEncryptor encrypts sent Opus frames with a keyring's active key, in
// the JS SDK's frame format. It refuses to send without an active key; the
// SDK's own encryptor keeps a removed key's cipher cached, so it is not used.
type frameEncryptor struct {
	ring *keyring

	mu    sync.Mutex
	gen   uint64
	block cipher.Block
}

// EncryptFrame encrypts one Opus frame.
func (e *frameEncryptor) EncryptFrame(frame []byte) ([]byte, error) {
	idx, key, gen, ok := e.ring.current()
	if !ok {
		return nil, errNoKey
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.block == nil || e.gen != gen {
		b, err := aes.NewCipher(key)
		if err != nil {
			return nil, err
		}
		e.block, e.gen = b, gen
	}
	return lksdk.EncryptGCMAudioSampleCustomCipher(frame, uint8(idx), e.block)
}
