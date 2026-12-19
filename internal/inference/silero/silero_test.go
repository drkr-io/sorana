package silero_test

import (
	"math"
	"testing"

	"drkr.io/sorana/audio"
	"drkr.io/sorana/internal/config"
	"drkr.io/sorana/internal/inference/inferencetest"
	"drkr.io/sorana/internal/inference/ort"
	"drkr.io/sorana/internal/inference/silero"
)

// chunks scores sig in 20 ms frames, as the listener feeds it, and
// returns the probability after each full model chunk.
func chunks(m *silero.Model, sig []int16) []float32 {
	s := m.NewStream()
	var out []float32
	fed := 0
	for len(sig) > 0 {
		n := min(len(sig), audio.InFrameSamples)
		p := s.Speech(sig[:n])
		before := fed / silero.Chunk
		fed += n
		if fed/silero.Chunk > before {
			out = append(out, p)
		}
		sig = sig[n:]
	}
	return out
}

func compare(t *testing.T, name string, got, want []float32, tol float64) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: %d chunks scored, want %d", name, len(got), len(want))
	}
	worst := 0.0
	for i := range got {
		worst = max(worst, math.Abs(float64(got[i]-want[i])))
	}
	if worst > tol {
		t.Errorf("%s: max deviation from the reference %.6f, want <= %g", name, worst, tol)
	}
}

// segments returns the speech segments as [start, end) chunk indices at
// a 0.5 threshold.
func segments(p []float32) [][2]int {
	var segs [][2]int
	for i := 0; i < len(p); i++ {
		if p[i] < 0.5 {
			continue
		}
		j := i
		for j < len(p) && p[j] >= 0.5 {
			j++
		}
		segs = append(segs, [2]int{i, j})
		i = j
	}
	return segs
}

// Both backends score the speech fixture like the Python reference, and
// within a tolerance of each other.
func TestSileroMatchesReference(t *testing.T) {
	r := inferencetest.Models(t)
	path := r.Models[config.SileroModel]
	sig, ref := inferencetest.SileroSignal(t), inferencetest.Ref(t)

	goModel, err := silero.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := ort.Load(r.ONNXRuntime, r.ORTAPIVersion)
	if err != nil {
		t.Fatal(err)
	}
	ortModel, err := silero.LoadORT(rt, path)
	if err != nil {
		t.Fatal(err)
	}
	defer ortModel.Close()

	onnx, pure := chunks(ortModel, sig), chunks(goModel, sig)
	compare(t, "ORT", onnx, ref.Silero, 1e-4)
	compare(t, "pure Go", pure, ref.Silero, 2e-3)
	compare(t, "pure Go vs ORT", pure, onnx, 2e-3)

	// Speech runs from chunk 15.6 (8000/512) to 105.3; the reference
	// segments it with a short dip between words, and detects it from
	// chunk 17 to 105.
	want := segments(ref.Silero)
	for name, p := range map[string][]float32{"ORT": onnx, "pure Go": pure} {
		got := segments(p)
		if len(got) != len(want) {
			t.Fatalf("%s segments %v, want %v", name, got, want)
		}
		for i := range got {
			if got[i] != want[i] {
				t.Errorf("%s segments %v, want %v", name, got, want)
			}
		}
	}
	if first, last := want[0][0], want[len(want)-1][1]; first != 17 || last != 106 {
		t.Errorf("speech detected in chunks [%d, %d), want [17, 106)", first, last)
	}
}

func BenchmarkPureGoChunk(b *testing.B) {
	r := inferencetest.Models(b)
	m, err := silero.Load(r.Models[config.SileroModel])
	if err != nil {
		b.Fatal(err)
	}
	s := m.NewStream()
	frame := make([]int16, silero.Chunk)
	for i := range frame {
		frame[i] = int16(8000 * math.Sin(float64(i)/5))
	}
	b.ReportAllocs()
	for b.Loop() {
		s.Speech(frame)
	}
}
