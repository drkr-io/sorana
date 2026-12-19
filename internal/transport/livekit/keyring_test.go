package livekit

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"testing"
	"time"

	lksdk "github.com/livekit/server-sdk-go/v2"

	"drkr.io/sorana/audio"
	"drkr.io/sorana/internal/calltransport"
	"drkr.io/sorana/internal/testsupport/vclock"
)

// testToken returns an unsigned access token for identity in room; plan
// reads its claims, and only a real SFU checks the signature.
func testToken(identity, room string) string {
	enc := func(v any) string {
		b, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(b)
	}
	return enc(map[string]string{"alg": "HS256", "typ": "JWT"}) + "." +
		enc(map[string]any{"sub": identity, "video": map[string]any{"room": room, "roomJoin": true}}) + ".sig"
}

func secret(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }

func own(i uint32, b byte) calltransport.Key {
	return calltransport.Key{Identity: "sorana", Index: i, Secret: secret(b)}
}

func remote(id string, i uint32, b byte) calltransport.Key {
	return calltransport.Key{Identity: id, Index: i, Secret: secret(b)}
}

// newTestTransport returns an encrypted, unstarted transport as "sorana".
func newTestTransport(t *testing.T, keys ...calltransport.Key) (*Transport, *vclock.Clock, *[]Event) {
	t.Helper()
	clk := vclock.New(vclock.NewTracker())
	var events []Event
	tp, err := New(Config{
		Endpoints: []Endpoint{{URL: "wss://sfu.example.org", Token: testToken("sorana", "call"), Purpose: Publish}},
		Encrypted: true,
		Keys:      keys,
		Clock:     clk,
		OnEvent:   func(e Event) { events = append(events, e) },
	})
	if err != nil {
		t.Fatal(err)
	}
	return tp, clk, &events
}

func wantCurrent(t *testing.T, tp *Transport, want uint32) {
	t.Helper()
	idx, _, _, ok := tp.local.current()
	if !ok || idx != want {
		t.Fatalf("sending with key %d (active %v), want %d", idx, ok, want)
	}
}

func wantKeys(t *testing.T, r *keyring, have []uint32, lack []uint32) {
	t.Helper()
	for _, i := range have {
		if _, err := r.GetKey(i); err != nil {
			t.Errorf("key %d: %v, want installed", i, err)
		}
	}
	for _, i := range lack {
		if _, err := r.GetKey(i); !errors.Is(err, errNoKey) {
			t.Errorf("key %d: err %v, want errNoKey", i, err)
		}
	}
}

func TestUpdateKeysRotatesAfterDelay(t *testing.T) {
	tp, clk, _ := newTestTransport(t, own(0, 1), remote("alice", 0, 2))
	wantCurrent(t, tp, 0) // the first key is used at once

	// A new own key is installed now and used RotationDelay later.
	if err := tp.UpdateKeys([]calltransport.Key{own(0, 1), own(1, 3), remote("alice", 0, 2), remote("alice", 1, 4)}); err != nil {
		t.Fatal(err)
	}
	wantKeys(t, &tp.local, []uint32{0, 1}, nil)
	wantKeys(t, tp.ring("alice"), []uint32{0, 1}, nil) // remote keys need no delay
	if err := clk.RunFor(DefaultRotationDelay - time.Millisecond); err != nil {
		t.Fatal(err)
	}
	wantCurrent(t, tp, 0)
	if err := clk.RunFor(time.Millisecond); err != nil {
		t.Fatal(err)
	}
	wantCurrent(t, tp, 1)

	// Dropping the old keys removes them; Alice's ring is replaced too.
	if err := tp.UpdateKeys([]calltransport.Key{own(1, 3), remote("alice", 1, 4)}); err != nil {
		t.Fatal(err)
	}
	wantCurrent(t, tp, 1)
	wantKeys(t, &tp.local, []uint32{1}, []uint32{0})
	wantKeys(t, tp.ring("alice"), []uint32{1}, []uint32{0})

	// An identity left out of the set is forgotten.
	if err := tp.UpdateKeys([]calltransport.Key{own(1, 3)}); err != nil {
		t.Fatal(err)
	}
	wantKeys(t, tp.ring("alice"), nil, []uint32{0, 1})
}

func TestUpdateKeysKeepsOldKeyUntilSwitch(t *testing.T) {
	tp, clk, _ := newTestTransport(t, own(0, 1))
	// The new set no longer lists key 0, but receivers may not hold key 1
	// yet: keep sending with 0 until the switch, then drop it.
	if err := tp.UpdateKeys([]calltransport.Key{own(1, 2)}); err != nil {
		t.Fatal(err)
	}
	wantCurrent(t, tp, 0)
	if err := clk.RunFor(DefaultRotationDelay); err != nil {
		t.Fatal(err)
	}
	wantCurrent(t, tp, 1)
	wantKeys(t, &tp.local, []uint32{1}, []uint32{0})
}

func TestUpdateKeysLatestRotationWins(t *testing.T) {
	tp, clk, _ := newTestTransport(t, own(0, 1))
	if err := tp.UpdateKeys([]calltransport.Key{own(0, 1), own(1, 2)}); err != nil {
		t.Fatal(err)
	}
	if err := clk.RunFor(DefaultRotationDelay / 2); err != nil {
		t.Fatal(err)
	}
	if err := tp.UpdateKeys([]calltransport.Key{own(0, 1), own(1, 2), own(2, 3)}); err != nil {
		t.Fatal(err)
	}
	// Key 1's switch was superseded: no switch to 1 at its deadline.
	if err := clk.RunFor(DefaultRotationDelay / 2); err != nil {
		t.Fatal(err)
	}
	wantCurrent(t, tp, 0)
	if err := clk.RunFor(DefaultRotationDelay / 2); err != nil {
		t.Fatal(err)
	}
	wantCurrent(t, tp, 2)
}

func TestUpdateKeysWithoutOwnKeyStopsSending(t *testing.T) {
	tp, _, events := newTestTransport(t, own(0, 1), own(1, 2))
	wantCurrent(t, tp, 1) // several initial keys: the last listed

	// The current key is revoked with no new one: switch at once to a key
	// receivers already hold.
	if err := tp.UpdateKeys([]calltransport.Key{own(0, 1)}); err != nil {
		t.Fatal(err)
	}
	wantCurrent(t, tp, 0)

	enc := &frameEncryptor{ring: &tp.local}
	if _, err := enc.EncryptFrame([]byte{0x78, 1, 2, 3}); err != nil {
		t.Fatal(err)
	}
	if err := tp.UpdateKeys(nil); err != nil {
		t.Fatal(err)
	}
	// The encryptor had key 0's cipher cached; it must still refuse.
	if out, err := enc.EncryptFrame([]byte{0x78, 1, 2, 3}); !errors.Is(err, errNoKey) || out != nil {
		t.Fatalf("EncryptFrame without a key = %x, %v; want errNoKey", out, err)
	}
	// Publish sends nothing and reports the missing key once.
	for range 3 {
		if err := tp.Publish(make(audio.Frame, audio.OutFrameSamples)); !errors.Is(err, errNoKey) {
			t.Fatalf("Publish without a key: %v, want errNoKey", err)
		}
	}
	want := []Event{{Kind: KeyMissing, Identity: "sorana", Index: 0}}
	if len(*events) != 1 || (*events)[0] != want[0] {
		t.Errorf("events = %+v, want %+v", *events, want)
	}
}

func TestInstallAndActivateAreSeparate(t *testing.T) {
	tp, _, _ := newTestTransport(t)
	if _, _, _, ok := tp.local.current(); ok {
		t.Fatal("a key is active before any was given")
	}
	if err := tp.ActivateLocalKey(0); !errors.Is(err, errNoKey) {
		t.Fatalf("activating a missing key: %v, want errNoKey", err)
	}
	if err := tp.InstallLocalKey(0, secret(1)); err != nil {
		t.Fatal(err)
	}
	if _, _, _, ok := tp.local.current(); ok {
		t.Fatal("installing a key activated it")
	}
	if err := tp.ActivateLocalKey(0); err != nil {
		t.Fatal(err)
	}
	wantCurrent(t, tp, 0)
	if err := tp.InstallLocalKey(1, secret(2)); err != nil {
		t.Fatal(err)
	}
	wantCurrent(t, tp, 0)
	if err := tp.ActivateLocalKey(1); err != nil {
		t.Fatal(err)
	}
	wantCurrent(t, tp, 1)

	if err := tp.SetRemoteKey("alice", 7, secret(3)); err != nil {
		t.Fatal(err)
	}
	wantKeys(t, tp.ring("alice"), []uint32{7}, nil)
	tp.ForgetParticipant("alice")
	wantKeys(t, tp.ring("alice"), nil, []uint32{7})
}

func TestKeyValidation(t *testing.T) {
	tp, _, _ := newTestTransport(t, own(0, 1))
	for name, keys := range map[string][]calltransport.Key{
		"index over 255": {own(256, 1)},
		"empty secret":   {{Identity: "alice", Index: 0}},
		"no identity":    {{Index: 0, Secret: secret(1)}},
	} {
		if err := tp.UpdateKeys(keys); err == nil {
			t.Errorf("%s: UpdateKeys accepted it", name)
		}
	}
	wantCurrent(t, tp, 0) // a rejected set changes nothing

	plain, err := New(Config{
		Endpoints: []Endpoint{{URL: "wss://sfu.example.org", Token: testToken("sorana", "call"), Purpose: Publish}},
		Clock:     vclock.New(vclock.NewTracker()),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := plain.UpdateKeys([]calltransport.Key{own(0, 1)}); !errors.Is(err, ErrNotEncrypted) {
		t.Errorf("UpdateKeys on an unencrypted call: %v, want ErrNotEncrypted", err)
	}
	if _, err := New(Config{
		Endpoints: []Endpoint{{URL: "wss://sfu.example.org", Token: testToken("sorana", "call"), Purpose: Publish}},
		Clock:     vclock.New(vclock.NewTracker()),
		Keys:      []calltransport.Key{own(0, 1)},
	}); err == nil {
		t.Error("New accepted keys for an unencrypted call")
	}
}

// TestFrameRoundTripAcrossRotation encrypts with the sending key ring and
// decrypts with the SDK's decryptor over a receiver's ring, the pairing a
// call uses, through a rotation.
func TestFrameRoundTripAcrossRotation(t *testing.T) {
	tp, clk, _ := newTestTransport(t, own(0, 1))
	enc := &frameEncryptor{ring: &tp.local}

	var rx keyring // the receiver's ring for "sorana"
	for i, b := range []byte{1, 2} {
		k, _ := deriveKey(secret(b))
		rx.install(uint32(i), k)
	}
	dec, err := lksdk.NewFrameDecryptor(&rx, lksdk.CodecOpus, nil)
	if err != nil {
		t.Fatal(err)
	}
	frame := []byte{0x78, 0xde, 0xad, 0xbe, 0xef}
	roundTrip := func(wantKID byte) {
		t.Helper()
		ct, err := enc.EncryptFrame(frame)
		if err != nil {
			t.Fatal(err)
		}
		if kid := ct[len(ct)-1]; kid != wantKID {
			t.Errorf("KID %d, want %d", kid, wantKID)
		}
		if ct[0] != frame[0] || bytes.Contains(ct, frame[1:]) {
			t.Errorf("ciphertext %x leaks the frame beyond the TOC byte", ct)
		}
		pt, err := dec.DecryptFrame(ct)
		if err != nil || !bytes.Equal(pt, frame) {
			t.Fatalf("DecryptFrame = %x, %v; want %x", pt, err, frame)
		}
	}
	roundTrip(0)
	if err := tp.UpdateKeys([]calltransport.Key{own(0, 1), own(1, 2)}); err != nil {
		t.Fatal(err)
	}
	roundTrip(0)
	if err := clk.RunFor(DefaultRotationDelay); err != nil {
		t.Fatal(err)
	}
	roundTrip(1)

	// A receiver without key 1 cannot decrypt the rotated frames.
	var old keyring
	k, _ := deriveKey(secret(1))
	old.install(0, k)
	oldDec, _ := lksdk.NewFrameDecryptor(&old, lksdk.CodecOpus, nil)
	ct, _ := enc.EncryptFrame(frame)
	if pt, err := oldDec.DecryptFrame(ct); err == nil {
		t.Fatalf("decrypted %x without the key", pt)
	}
}
