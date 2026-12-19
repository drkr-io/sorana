package livekit

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/json"
	"errors"
	"flag"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	lksdk "github.com/livekit/server-sdk-go/v2"

	"drkr.io/sorana/audio"
	"drkr.io/sorana/internal/dsp"
)

// Seam C: Go<->JS frame-crypto vectors, recorded with livekit-client's own
// E2EE worker (testdata/jsvectors.mjs), asserted on decoded audio.
//
// Re-record with livekit-client installed (npm install livekit-client@2.26.3):
//
//	LIVEKIT_CLIENT=<dir>/node_modules/livekit-client go test ./internal/transport/livekit -run TestRecordJSVectors -record-js
var recordJS = flag.Bool("record-js", false, "re-record testdata/gcm_vectors.json with livekit-client under node")

const (
	vectorsFile   = "testdata/gcm_vectors.json"
	vectorFrames  = 100 // 2 s
	vectorRotate  = 50  // the sender switches from key 0 to key 1 here
	jsToneHz      = 440
	soranaToneHz  = 660
	toneAmplitude = 0.3
)

// gcmVectors are the recorded vectors.
type gcmVectors struct {
	LivekitClient string `json:"livekit_client"`
	// JSSecrets are the JS publisher's raw keys, by index.
	JSSecrets [][]byte `json:"js_secrets"`
	// SoranaSecrets are the Go publisher's raw keys, by index.
	SoranaSecrets [][]byte `json:"sorana_secrets"`
	RotateAt      int      `json:"rotate_at"`
	// JSEncrypted: a 440 Hz tone, Opus-encoded by internal/dsp and
	// encrypted by the JS worker, key 0 then key 1.
	JSEncrypted [][]byte `json:"js_encrypted"`
	// SoranaEncrypted: a 660 Hz tone encrypted by Sorana's encryptor, key 0
	// then key 1; JSDecrypted is what the JS worker made of it.
	SoranaEncrypted [][]byte `json:"sorana_encrypted"`
	JSDecrypted     [][]byte `json:"js_decrypted"`
}

func loadVectors(t *testing.T) *gcmVectors {
	t.Helper()
	b, err := os.ReadFile(vectorsFile)
	if err != nil {
		t.Fatal(err)
	}
	var v gcmVectors
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	if len(v.JSEncrypted) != vectorFrames || len(v.SoranaEncrypted) != vectorFrames || len(v.JSDecrypted) != vectorFrames {
		t.Fatalf("vectors hold %d/%d/%d frames, want %d", len(v.JSEncrypted), len(v.SoranaEncrypted), len(v.JSDecrypted), vectorFrames)
	}
	return &v
}

// ringOf returns a key ring holding secrets at their indexes.
func ringOf(t *testing.T, secrets [][]byte) *keyring {
	t.Helper()
	r := &keyring{}
	for i, s := range secrets {
		k, err := deriveKey(s)
		if err != nil {
			t.Fatal(err)
		}
		r.install(uint32(i), k)
	}
	return r
}

// toneFrames Opus-encodes a sine as internal/dsp publishes it.
func toneFrames(t *testing.T, hz float64, n int) [][]byte {
	t.Helper()
	enc, err := dsp.NewEncoder(dsp.DefaultBitrate)
	if err != nil {
		t.Fatal(err)
	}
	f := make(audio.Frame, audio.OutFrameSamples)
	pkt := make([]byte, dsp.MaxPacketBytes)
	var phase float64
	out := make([][]byte, n)
	for i := range out {
		for j := range f {
			f[j] = int16(toneAmplitude * math.MaxInt16 * math.Sin(phase))
			phase += 2 * math.Pi * hz / audio.OutRate
		}
		m, err := enc.Encode(f, pkt)
		if err != nil {
			t.Fatal(err)
		}
		out[i] = bytes.Clone(pkt[:m])
	}
	return out
}

// wantTone decodes Opus frames at 16 kHz and asserts they carry a loud tone
// at hz: the receiver hears the sender's audio, not noise or silence.
func wantTone(t *testing.T, frames [][]byte, hz float64) {
	t.Helper()
	dec, err := dsp.NewDecoder(audio.InRate)
	if err != nil {
		t.Fatal(err)
	}
	var pcm []int16
	for i, f := range frames {
		p, err := dec.Decode(f)
		if err != nil {
			t.Fatalf("frame %d: opus: %v", i, err)
		}
		if i >= 5 { // past the decoder's start-up
			pcm = append(pcm, p...)
		}
	}
	db, frac := toneOf(pcm, hz, audio.InRate)
	if db < -20 || frac < 0.9 {
		t.Errorf("decoded audio: %.1f dBFS with %.3f of its energy at %v Hz; want a loud %v Hz tone", db, frac, hz, hz)
	}
}

// toneOf returns the RMS level in dBFS and the fraction of energy at hz
// (Goertzel).
func toneOf(pcm []int16, hz float64, rate int) (db, frac float64) {
	w := 2 * math.Pi * hz / float64(rate)
	coeff := 2 * math.Cos(w)
	var s1, s2, energy float64
	for _, v := range pcm {
		x := float64(v) / 32768
		energy += x * x
		s1, s2 = x+coeff*s1-s2, s1
	}
	if energy == 0 {
		return -120, 0
	}
	n := float64(len(pcm))
	power := s1*s1 + s2*s2 - coeff*s1*s2
	return 10 * math.Log10(energy/n), 2 * power / (n * energy)
}

// referenceDecrypt decrypts one frame by the JS worker's rules, with the
// standard library alone: the TOC byte is clear and authenticated, the
// trailer is [IV][IV length][KID].
func referenceDecrypt(frame []byte, keys [][]byte) ([]byte, error) {
	if len(frame) < 3 {
		return nil, errors.New("short frame")
	}
	kid := int(frame[len(frame)-1])
	ivLen := int(frame[len(frame)-2])
	if kid >= len(keys) || len(frame) < 1+ivLen+2+16 {
		return nil, errors.New("bad trailer")
	}
	block, err := aes.NewCipher(keys[kid])
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCMWithNonceSize(block, ivLen)
	if err != nil {
		return nil, err
	}
	iv := frame[len(frame)-2-ivLen : len(frame)-2]
	pt, err := gcm.Open(nil, iv, frame[1:len(frame)-2-ivLen], frame[:1])
	if err != nil {
		return nil, err
	}
	return append([]byte{frame[0]}, pt...), nil
}

func derived(t *testing.T, secrets [][]byte) [][]byte {
	t.Helper()
	out := make([][]byte, len(secrets))
	for i, s := range secrets {
		k, err := deriveKey(s)
		if err != nil {
			t.Fatal(err)
		}
		out[i] = k
	}
	return out
}

// TestJSFramesDecryptToTheirAudio: Sorana decrypts what Element Call's JS
// SDK encrypts, through its rotation, to the JS sender's tone.
func TestJSFramesDecryptToTheirAudio(t *testing.T) {
	v := loadVectors(t)
	dec, err := lksdk.NewFrameDecryptor(ringOf(t, v.JSSecrets), lksdk.CodecOpus, nil)
	if err != nil {
		t.Fatal(err)
	}
	plain := make([][]byte, len(v.JSEncrypted))
	for i, f := range v.JSEncrypted {
		wantKID := byte(0)
		if i >= v.RotateAt {
			wantKID = 1
		}
		if kid := f[len(f)-1]; kid != wantKID {
			t.Fatalf("frame %d has KID %d, want %d", i, kid, wantKID)
		}
		if plain[i], err = dec.DecryptFrame(f); err != nil {
			t.Fatalf("frame %d: %v", i, err)
		}
	}
	wantTone(t, plain, jsToneHz)

	// A receiver that never got key 1 decrypts nothing after the rotation.
	stale, _ := lksdk.NewFrameDecryptor(ringOf(t, v.JSSecrets[:1]), lksdk.CodecOpus, nil)
	for i, f := range v.JSEncrypted[v.RotateAt:] {
		if pt, err := stale.DecryptFrame(f); err == nil {
			t.Fatalf("frame %d decrypted to %x without its key", v.RotateAt+i, pt)
		}
	}
}

// TestSoranaFramesDecryptedByJS: the JS SDK decrypted Sorana's frames,
// through Sorana's rotation, to Sorana's tone, and to exactly the bytes
// Sorana's own decryptor yields.
func TestSoranaFramesDecryptedByJS(t *testing.T) {
	v := loadVectors(t)
	dec, err := lksdk.NewFrameDecryptor(ringOf(t, v.SoranaSecrets), lksdk.CodecOpus, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i, f := range v.SoranaEncrypted {
		if v.JSDecrypted[i] == nil {
			t.Fatalf("frame %d: the JS worker dropped it", i)
		}
		pt, err := dec.DecryptFrame(f)
		if err != nil {
			t.Fatalf("frame %d: %v", i, err)
		}
		if !bytes.Equal(pt, v.JSDecrypted[i]) {
			t.Fatalf("frame %d: JS decrypted %x, Go %x", i, v.JSDecrypted[i], pt)
		}
	}
	if kid := v.SoranaEncrypted[v.RotateAt][len(v.SoranaEncrypted[v.RotateAt])-1]; kid != 1 {
		t.Fatalf("Sorana frames carry no rotation: KID %d after it", kid)
	}
	wantTone(t, v.JSDecrypted, soranaToneHz)
}

// TestEncryptorKeepsJSFormat checks today's encryptor, not a recording,
// against the JS format: a standard-library decryptor written to the JS
// worker's rules, itself checked on the JS-encrypted vectors.
func TestEncryptorKeepsJSFormat(t *testing.T) {
	v := loadVectors(t)
	jsKeys := derived(t, v.JSSecrets)
	sdk, _ := lksdk.NewFrameDecryptor(ringOf(t, v.JSSecrets), lksdk.CodecOpus, nil)
	for i, f := range v.JSEncrypted {
		ref, err := referenceDecrypt(f, jsKeys)
		if err != nil {
			t.Fatalf("reference decrypt of JS frame %d: %v", i, err)
		}
		got, _ := sdk.DecryptFrame(f)
		if !bytes.Equal(ref, got) {
			t.Fatalf("JS frame %d: reference %x, SDK %x", i, ref, got)
		}
	}

	enc, frames := soranaEncryptor(t, v.SoranaSecrets)
	keys := derived(t, v.SoranaSecrets)
	var plain [][]byte
	for i, f := range frames {
		ct := enc(i, f)
		if ct[len(ct)-2] != 12 {
			t.Fatalf("frame %d: IV length %d, want 12", i, ct[len(ct)-2])
		}
		pt, err := referenceDecrypt(ct, keys)
		if err != nil {
			t.Fatalf("frame %d: %v", i, err)
		}
		if !bytes.Equal(pt, f) {
			t.Fatalf("frame %d: round trip %x, want %x", i, pt, f)
		}
		plain = append(plain, pt)
	}
	wantTone(t, plain, soranaToneHz)
}

// soranaEncryptor returns a 660 Hz tone and a func encrypting frame i of it
// as the transport does, with key 0 and then, from vectorRotate on, key 1.
func soranaEncryptor(t *testing.T, secrets [][]byte) (func(int, []byte) []byte, [][]byte) {
	t.Helper()
	ring := ringOf(t, secrets)
	if err := ring.activate(0); err != nil {
		t.Fatal(err)
	}
	enc := &frameEncryptor{ring: ring}
	return func(i int, f []byte) []byte {
		if i == vectorRotate {
			if err := ring.activate(1); err != nil {
				t.Fatal(err)
			}
		}
		ct, err := enc.EncryptFrame(f)
		if err != nil {
			t.Fatal(err)
		}
		return ct
	}, toneFrames(t, soranaToneHz, vectorFrames)
}

func TestRecordJSVectors(t *testing.T) {
	if !*recordJS {
		t.Skip("records only with -record-js")
	}
	lkc := os.Getenv("LIVEKIT_CLIENT")
	if lkc == "" {
		t.Fatal("set LIVEKIT_CLIENT to the livekit-client package directory")
	}
	pkg, err := os.ReadFile(filepath.Join(lkc, "package.json"))
	if err != nil {
		t.Fatal(err)
	}
	var meta struct{ Version string }
	if err := json.Unmarshal(pkg, &meta); err != nil {
		t.Fatal(err)
	}

	v := gcmVectors{
		LivekitClient: meta.Version,
		JSSecrets:     [][]byte{secret(0x4a), secret(0x4b)},
		SoranaSecrets: [][]byte{secret(0x53), secret(0x54)},
		RotateAt:      vectorRotate,
	}
	enc, frames := soranaEncryptor(t, v.SoranaSecrets)
	for i, f := range frames {
		v.SoranaEncrypted = append(v.SoranaEncrypted, enc(i, f))
	}
	in, err := json.Marshal(map[string]any{
		"jsSecrets":     v.JSSecrets,
		"soranaSecrets": v.SoranaSecrets,
		"rotateAt":      v.RotateAt,
		"encode":        toneFrames(t, jsToneHz, vectorFrames),
		"decode":        v.SoranaEncrypted,
	})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	inPath, outPath := filepath.Join(dir, "in.json"), filepath.Join(dir, "out.json")
	if err := os.WriteFile(inPath, in, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("node", "testdata/jsvectors.mjs", inPath, outPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
	b, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	var out struct{ Encoded, Decoded [][]byte }
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	v.JSEncrypted, v.JSDecrypted = out.Encoded, out.Decoded
	b, err = json.MarshalIndent(v, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(vectorsFile, append(b, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}
