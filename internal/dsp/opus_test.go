package dsp

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"

	"drkr.io/sorana/audio"
)

const packetsFile = "opus-sweep.packets"

// opusSweep is the codec test signal: a speech-band sweep at OutRate.
func opusSweep() []int16 {
	return sweep(audio.OutRate, 50, 7000, 1.5, 0.5)
}

func encodeAll(t testing.TB, pcm []int16) [][]byte {
	t.Helper()
	enc, err := NewEncoder(DefaultBitrate)
	if err != nil {
		t.Fatal(err)
	}
	var packets [][]byte
	buf := make([]byte, MaxPacketBytes)
	for i := 0; i < len(pcm); i += audio.OutFrameSamples {
		n, err := enc.Encode(pcm[i:i+audio.OutFrameSamples], buf)
		if err != nil {
			t.Fatal(err)
		}
		packets = append(packets, bytes.Clone(buf[:n]))
	}
	return packets
}

func decodeAll(t testing.TB, rate int, packets [][]byte) []int16 {
	t.Helper()
	dec, err := NewDecoder(rate)
	if err != nil {
		t.Fatal(err)
	}
	var pcm []int16
	for i, p := range packets {
		got, err := dec.Decode(p)
		if err != nil {
			t.Fatalf("packet %d: %v", i, err)
		}
		if want := rate / 1000 * int(audio.FrameDuration.Milliseconds()); len(got) != want {
			t.Fatalf("packet %d: %d samples, want %d", i, len(got), want)
		}
		pcm = append(pcm, got...)
	}
	return pcm
}

// marshalPackets frames each packet with a little-endian uint16 length.
func marshalPackets(packets [][]byte) []byte {
	var b []byte
	for _, p := range packets {
		b = binary.LittleEndian.AppendUint16(b, uint16(len(p)))
		b = append(b, p...)
	}
	return b
}

func unmarshalPackets(t *testing.T, b []byte) [][]byte {
	t.Helper()
	var packets [][]byte
	for len(b) > 0 {
		if len(b) < 2 {
			t.Fatal("truncated packet length")
		}
		n := int(binary.LittleEndian.Uint16(b))
		if len(b) < 2+n {
			t.Fatal("truncated packet")
		}
		packets = append(packets, b[2:2+n])
		b = b[2+n:]
	}
	return packets
}

// TestOpusEncoderGolden pins the encoder's packets for the sweep byte for
// byte; the packets are also the decoder fixture.
func TestOpusEncoderGolden(t *testing.T) {
	got := marshalPackets(encodeAll(t, opusSweep()))
	path := filepath.Join("testdata", packetsFile)
	if *update {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run with -update to create it)", err)
	}
	if !bytes.Equal(want, got) {
		t.Errorf("encoded packets differ from %s (run with -update to accept)", path)
	}
}

// TestOpusDecoderGolden pins the decoded fixture packets at both internal
// rates bit-exactly.
func TestOpusDecoderGolden(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("testdata", packetsFile))
	if err != nil {
		t.Fatalf("%v (run TestOpusEncoderGolden with -update to create it)", err)
	}
	packets := unmarshalPackets(t, b)
	for _, rate := range []int{audio.InRate, audio.OutRate} {
		t.Run(fmt.Sprint(rate), func(t *testing.T) {
			got := decodeAll(t, rate, packets)
			header := fmt.Sprintf("# testdata/%s (sweep 50-7000 Hz, 1.5 s, -6 dBFS, %d bit/s) decoded at %d Hz.\n"+
				"# Regenerate: go test ./internal/dsp -run 'TestOpus.*Golden' -update\n", packetsFile, DefaultBitrate, rate)
			checkGolden(t, fmt.Sprintf("opus-decode-%d.golden", rate), golden(header, got, rate, 16))
		})
	}
}

// TestOpusRoundTripPreservesFrequency encodes the sweep and decodes it at
// both rates: the power must survive and the energy stay in the swept band.
func TestOpusRoundTripPreservesFrequency(t *testing.T) {
	in := opusSweep()
	packets := encodeAll(t, in)
	for _, rate := range []int{audio.InRate, audio.OutRate} {
		t.Run(fmt.Sprint(rate), func(t *testing.T) {
			got := decodeAll(t, rate, packets)
			gain := db(power(got) / power(in))
			spec, n := spectrum(got)
			out := db(bandEnergy(spec, n, rate, 7700, math.Inf(1)) / total(spec))
			t.Logf("gain %.2f dB, out of band %.1f dB", gain, out)
			if math.Abs(gain) > 1 {
				t.Errorf("power changed by %.2f dB, want within 1 dB", gain)
			}
			if out > -40 {
				t.Errorf("energy above the sweep is %.1f dB of total, want <= -40 dB", out)
			}
		})
	}
}

func TestOpusConcealContinuesTone(t *testing.T) {
	in := sweep(audio.OutRate, 440, 440, 0.4, 0.5)
	dec, err := NewDecoder(audio.InRate)
	if err != nil {
		t.Fatal(err)
	}
	packets := encodeAll(t, in)
	for _, p := range packets[:len(packets)/2] {
		if _, err := dec.Decode(p); err != nil {
			t.Fatal(err)
		}
	}
	f, err := dec.Conceal()
	if err != nil {
		t.Fatal(err)
	}
	if len(f) != audio.InFrameSamples {
		t.Fatalf("concealed %d samples, want %d", len(f), audio.InFrameSamples)
	}
	if d := db(power(f) / power(in)); d < -20 {
		t.Errorf("concealed frame is %.1f dB below the tone, want a continuation", d)
	}
	// The next packet is CELT-only, so recovery conceals rather than fails.
	f, err = dec.Recover(packets[len(packets)/2+1])
	if err != nil {
		t.Fatal(err)
	}
	if len(f) != audio.InFrameSamples {
		t.Fatalf("recovered %d samples, want %d", len(f), audio.InFrameSamples)
	}
}

func TestOpusRejects(t *testing.T) {
	if _, err := NewDecoder(44100); err == nil {
		t.Error("NewDecoder(44100) succeeded")
	}
	enc, err := NewEncoder(DefaultBitrate)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := enc.Encode(make(audio.Frame, audio.InFrameSamples), make([]byte, MaxPacketBytes)); err == nil {
		t.Error("encoding a 16 kHz frame succeeded")
	}
}
