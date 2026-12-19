package dsp

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"flag"
	"fmt"
	"math"
	"math/bits"
	"math/cmplx"
	"os"
	"path/filepath"
	"testing"

	"drkr.io/sorana/audio"
)

var update = flag.Bool("update", false, "rewrite the golden files in testdata")

// sweep returns a linear sine sweep from f0 to f1 Hz over seconds at rate,
// with amplitude amp (of full scale) and 10 ms raised-cosine fades so its
// edges add no broadband clicks. The length is rounded up to whole frames.
func sweep(rate int, f0, f1, seconds, amp float64) []int16 {
	frame := rate / 1000 * int(audio.FrameDuration.Milliseconds())
	n := int(math.Ceil(seconds*float64(rate)/float64(frame))) * frame
	total := float64(n) / float64(rate)
	fade := 0.010 * float64(rate)
	out := make([]int16, n)
	for i := range out {
		t := float64(i) / float64(rate)
		phase := 2 * math.Pi * (f0*t + (f1-f0)*t*t/(2*total))
		g := amp
		if d := min(float64(i), float64(n-1-i)); d < fade {
			g *= 0.5 - 0.5*math.Cos(math.Pi*d/fade)
		}
		out[i] = int16(math.Round(g * 32767 * math.Sin(phase)))
	}
	return out
}

// power returns the mean square of pcm.
func power(pcm []int16) float64 {
	var s float64
	for _, v := range pcm {
		s += float64(v) * float64(v)
	}
	return s / float64(len(pcm))
}

func db(ratio float64) float64 {
	return 10 * math.Log10(ratio)
}

// spectrum returns the power spectrum of pcm, Hann-windowed over its whole
// length and zero-padded to a power of two N, as bins 0 to N/2, and N. The
// window keeps the abrupt spectral edges of a sweep from leaking.
func spectrum(pcm []int16) ([]float64, int) {
	n := 1 << bits.Len(uint(len(pcm)-1))
	x := make([]complex128, n)
	for i, v := range pcm {
		w := 0.5 - 0.5*math.Cos(2*math.Pi*float64(i)/float64(len(pcm)-1))
		x[i] = complex(w*float64(v), 0)
	}
	fft(x)
	p := make([]float64, n/2+1)
	for k := range p {
		a := cmplx.Abs(x[k])
		p[k] = a * a
	}
	return p, n
}

// fft is an in-place iterative radix-2 DFT; len(x) must be a power of two.
func fft(x []complex128) {
	n := len(x)
	shift := bits.UintSize - bits.Len(uint(n-1))
	for i := range x {
		if j := int(bits.Reverse(uint(i)) >> shift); j > i {
			x[i], x[j] = x[j], x[i]
		}
	}
	for size := 2; size <= n; size <<= 1 {
		step := cmplx.Exp(complex(0, -2*math.Pi/float64(size)))
		for start := 0; start < n; start += size {
			w := complex(1, 0)
			for k := range size / 2 {
				a, b := x[start+k], w*x[start+k+size/2]
				x[start+k], x[start+k+size/2] = a+b, a-b
				w *= step
			}
		}
	}
}

// bandEnergy sums the spectrum bins with frequency in [lo, hi) Hz.
func bandEnergy(spec []float64, n, rate int, lo, hi float64) float64 {
	var s float64
	for k, v := range spec {
		if f := float64(k) * float64(rate) / float64(n); f >= lo && f < hi {
			s += v
		}
	}
	return s
}

func total(spec []float64) float64 {
	var s float64
	for _, v := range spec {
		s += v
	}
	return s
}

// golden renders pcm as a golden record: its SHA-256, which pins it
// bit-exactly, and a band-energy table that makes a mismatch readable.
func golden(header string, pcm []int16, rate, bands int) []byte {
	var b bytes.Buffer
	b.WriteString(header)
	raw := make([]byte, 2*len(pcm))
	for i, v := range pcm {
		binary.LittleEndian.PutUint16(raw[2*i:], uint16(v))
	}
	sum := sha256.Sum256(raw)
	fmt.Fprintf(&b, "samples %d\nsha256 s16le %s\n", len(pcm), hex.EncodeToString(sum[:]))
	spec, n := spectrum(pcm)
	all := total(spec)
	width := float64(rate) / 2 / float64(bands)
	fmt.Fprintf(&b, "%-13s %s\n", "band_hz", "energy_db (Hann-windowed, of total)")
	for i := range bands {
		lo, hi := float64(i)*width, float64(i+1)*width
		if i == bands-1 {
			hi = math.Inf(1)
		}
		e := max(-140, db(bandEnergy(spec, n, rate, lo, hi)/all))
		fmt.Fprintf(&b, "%-13s %.1f\n", fmt.Sprintf("%.0f-%.0f", lo, float64(i+1)*width), e)
	}
	return b.Bytes()
}

// checkGolden compares got with testdata/name, or rewrites it with -update.
func checkGolden(t *testing.T, name string, got []byte) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *update {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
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
		t.Errorf("%s differs (run with -update to accept):\n--- want\n%s--- got\n%s", path, want, got)
	}
}
