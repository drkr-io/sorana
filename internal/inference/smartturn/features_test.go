package smartturn

import (
	"math"
	"math/cmplx"
	"math/rand/v2"
	"testing"

	"drkr.io/sorana/internal/inference/inferencetest"
)

// The features of the fixture's first second match transformers'
// WhisperFeatureExtractor, as smart-turn's inference.py calls it.
func TestFeaturesMatchWhisperFeatureExtractor(t *testing.T) {
	pcm := inferencetest.Speech(t)[:SampleRate]
	want := inferencetest.MelTail(t) // frames 680..799
	const first, n = 680, Frames - 680
	got := NewExtractor().Features(pcm)

	worst := 0.0
	for m := range Mels {
		for i := range n {
			d := math.Abs(float64(got[m*Frames+first+i] - want[m*n+i]))
			if d > worst {
				worst = d
			}
		}
	}
	// Features are log10 mel energies divided by 4: 1e-4 is a 0.1%
	// energy difference.
	if worst > 1e-4 {
		t.Errorf("max deviation from the reference %.6f, want <= 1e-4", worst)
	}
	t.Logf("max deviation from the reference %.2g", worst)
	// Frames before the speech (and its STFT reach) all hold the
	// padding's features, which the reference has at frame 680.
	for f := range first {
		for m := range Mels {
			if d := math.Abs(float64(got[m*Frames+f] - want[m*n])); d > 1e-4 {
				t.Fatalf("padding frame %d mel %d = %v, want %v", f, m, got[m*Frames+f], want[m*n])
			}
		}
	}
}

// A Turn longer than 8 s is scored on its last 8 s only.
func TestFeaturesKeepLastWindow(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	long := make([]int16, Window+12345)
	for i := range long {
		long[i] = int16(r.IntN(20000) - 10000)
	}
	a := append([]float32(nil), NewExtractor().Features(long)...)
	b := NewExtractor().Features(long[len(long)-Window:])
	for i := range a {
		if a[i] != b[i] {
			t.Fatalf("feature %d = %v, want %v", i, a[i], b[i])
		}
	}
}

// An Extractor's result does not depend on what it computed before.
func TestFeaturesReuse(t *testing.T) {
	speech := inferencetest.Speech(t)
	e := NewExtractor()
	e.Features(speech)
	got := append([]float32(nil), e.Features(speech[:SampleRate])...)
	want := NewExtractor().Features(speech[:SampleRate])
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("feature %d = %v after reuse, want %v", i, got[i], want[i])
		}
	}
}

func TestFFTMatchesDFT(t *testing.T) {
	r := rand.New(rand.NewPCG(3, 4))
	for _, n := range []int{nFFT, 60, 16} {
		x := make([]complex128, n)
		for i := range x {
			x[i] = complex(r.NormFloat64(), r.NormFloat64())
		}
		want := make([]complex128, n)
		for k := range n {
			for j := range n {
				want[k] += x[j] * cmplx.Exp(complex(0, -2*math.Pi*float64(j*k)/float64(n)))
			}
		}
		newFFT(n).transform(x)
		for k := range n {
			if cmplx.Abs(x[k]-want[k]) > 1e-9 {
				t.Fatalf("n=%d bin %d = %v, want %v", n, k, x[k], want[k])
			}
		}
	}
}

func BenchmarkFeatures(b *testing.B) {
	r := rand.New(rand.NewPCG(5, 6))
	pcm := make([]int16, Window)
	for i := range pcm {
		pcm[i] = int16(r.IntN(20000) - 10000)
	}
	e := NewExtractor()
	b.ReportAllocs()
	for b.Loop() {
		e.Features(pcm)
	}
}
