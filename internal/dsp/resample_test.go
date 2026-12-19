package dsp

import (
	"fmt"
	"math"
	"testing"

	"drkr.io/sorana/audio"
)

var resampleCases = []struct{ in, out int }{
	{48000, 16000},
	{16000, 48000},
	{24000, 48000},
}

// resampleFrames feeds pcm through a new Resampler in 20 ms frames.
func resampleFrames(t testing.TB, in, out int, pcm []int16) []int16 {
	t.Helper()
	r, err := NewResampler(in, out)
	if err != nil {
		t.Fatal(err)
	}
	frame := in / 1000 * int(audio.FrameDuration.Milliseconds())
	got := make([]int16, 0, r.OutLen(len(pcm)))
	buf := make([]int16, r.OutLen(frame))
	for i := 0; i < len(pcm); i += frame {
		n := r.Process(buf, pcm[i:i+frame])
		if want := out / 1000 * int(audio.FrameDuration.Milliseconds()); n != want {
			t.Fatalf("frame %d: %d samples out, want %d", i/frame, n, want)
		}
		got = append(got, buf[:n]...)
	}
	return got
}

// TestResampleGolden pins the output for a sweep across the whole input band
// bit-exactly.
func TestResampleGolden(t *testing.T) {
	for _, c := range resampleCases {
		t.Run(fmt.Sprintf("%d-%d", c.in, c.out), func(t *testing.T) {
			f1 := 0.98 * float64(c.in) / 2
			got := resampleFrames(t, c.in, c.out, sweep(c.in, 20, f1, 1.5, 0.5))
			header := fmt.Sprintf("# Linear sine sweep 20-%.0f Hz, 1.5 s, -6 dBFS, resampled %d -> %d Hz in 20 ms frames.\n"+
				"# Regenerate: go test ./internal/dsp -run TestResampleGolden -update\n", f1, c.in, c.out)
			checkGolden(t, fmt.Sprintf("resample-%d-%d.golden", c.in, c.out), golden(header, got, c.out, 16))
		})
	}
}

// TestResamplePreservesPassband checks that a sweep below the pass edge keeps
// its power and stays in its band.
func TestResamplePreservesPassband(t *testing.T) {
	for _, c := range resampleCases {
		t.Run(fmt.Sprintf("%d-%d", c.in, c.out), func(t *testing.T) {
			edge := resamplePass * float64(min(c.in, c.out)) / 2
			f1 := 0.95 * edge
			in := sweep(c.in, 50, f1, 1.5, 0.5)
			got := resampleFrames(t, c.in, c.out, in)

			gain := db(power(got) / power(in))
			spec, n := spectrum(got)
			out := db(bandEnergy(spec, n, c.out, 1.1*f1, math.Inf(1)) / total(spec))
			t.Logf("gain %.4f dB, above %.0f Hz %.1f dB", gain, 1.1*f1, out)
			if math.Abs(gain) > 0.05 {
				t.Errorf("power changed by %.3f dB, want within 0.05 dB", gain)
			}
			if out > -80 {
				t.Errorf("energy above the sweep (%.0f Hz) is %.1f dB of total, want <= -80 dB", 1.1*f1, out)
			}
		})
	}
}

// TestResampleRejectsAliases checks that content above the output Nyquist
// frequency does not fold back when downsampling, and that upsampling adds
// no images above the input Nyquist frequency.
func TestResampleRejectsAliases(t *testing.T) {
	t.Run("48000-16000", func(t *testing.T) {
		in := sweep(48000, 8200, 23500, 1.5, 0.5)
		got := resampleFrames(t, 48000, 16000, in)
		d := db(power(got) / power(in))
		t.Logf("aliased power %.1f dB", d)
		if d > -85 {
			t.Errorf("aliased power is %.1f dB of the input, want <= -85 dB", d)
		}
	})
	for _, c := range resampleCases[1:] {
		t.Run(fmt.Sprintf("%d-%d", c.in, c.out), func(t *testing.T) {
			nyq := float64(c.in) / 2
			got := resampleFrames(t, c.in, c.out, sweep(c.in, 50, 0.98*nyq, 1.5, 0.5))
			spec, n := spectrum(got)
			// Images of content up to the pass edge start beyond the
			// input Nyquist frequency mirrored about it.
			lo := 2*nyq - resamplePass*nyq
			d := db(bandEnergy(spec, n, c.out, lo, math.Inf(1)) / total(spec))
			t.Logf("image energy above %.0f Hz %.1f dB", lo, d)
			if d > -85 {
				t.Errorf("image energy above %.0f Hz is %.1f dB of total, want <= -85 dB", lo, d)
			}
		})
	}
}

func TestResampleChunkingInvariant(t *testing.T) {
	in := sweep(48000, 20, 23000, 0.2, 0.5)
	want := resampleFrames(t, 48000, 16000, in)

	r, err := NewResampler(48000, 16000)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]int16, 0, len(want))
	buf := make([]int16, r.OutLen(len(in)))
	for i, step := 0, 1; i < len(in); i, step = i+step, step%2500+7 {
		n := r.Process(buf, in[i:min(len(in), i+step)])
		got = append(got, buf[:n]...)
	}
	if len(got) != len(want) {
		t.Fatalf("%d samples, want %d", len(got), len(want))
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("sample %d is %d, want %d", i, got[i], want[i])
		}
	}
}

func TestResampleReset(t *testing.T) {
	in := sweep(16000, 100, 4000, 0.1, 0.5)
	want := resampleFrames(t, 16000, 48000, in)
	r, err := NewResampler(16000, 48000)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]int16, r.OutLen(len(in)))
	r.Process(buf, sweep(16000, 3000, 3000, 0.05, 0.9))
	r.Reset()
	n := r.Process(buf, in)
	for i := range n {
		if buf[i] != want[i] {
			t.Fatalf("sample %d after Reset is %d, want %d", i, buf[i], want[i])
		}
	}
}

func TestResampleIdentity(t *testing.T) {
	r, err := NewResampler(48000, 48000)
	if err != nil {
		t.Fatal(err)
	}
	in := sweep(48000, 100, 20000, 0.02, 0.5)
	out := make([]int16, len(in))
	if n := r.Process(out, in); n != len(in) || r.Delay() != 0 {
		t.Fatalf("n=%d delay=%v", n, r.Delay())
	}
	for i := range in {
		if in[i] != out[i] {
			t.Fatalf("sample %d changed", i)
		}
	}
}

func TestResampleRejectsLargeRatios(t *testing.T) {
	for _, c := range []struct{ in, out int }{{44100, 48000}, {48000, 0}, {8000, 96000}} {
		if _, err := NewResampler(c.in, c.out); err == nil {
			t.Errorf("NewResampler(%d, %d) succeeded", c.in, c.out)
		}
	}
}

// TestResampleDelay checks the reported group delay against where an
// impulse's peak lands.
func TestResampleDelay(t *testing.T) {
	for _, c := range resampleCases {
		r, err := NewResampler(c.in, c.out)
		if err != nil {
			t.Fatal(err)
		}
		in := make([]int16, c.in/10)
		in[0] = 16384
		out := make([]int16, r.OutLen(len(in)))
		n := r.Process(out, in)
		peak := 0
		for i := range n {
			if out[i] > out[peak] {
				peak = i
			}
		}
		if math.Abs(float64(peak)-r.Delay()) > 0.5 {
			t.Errorf("%d -> %d: impulse peak at %d, Delay %.2f", c.in, c.out, peak, r.Delay())
		}
	}
}
