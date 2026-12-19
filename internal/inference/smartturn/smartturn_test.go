package smartturn_test

import (
	"math"
	"sync"
	"testing"

	"drkr.io/sorana/internal/config"
	"drkr.io/sorana/internal/inference/inferencetest"
	"drkr.io/sorana/internal/inference/ort"
	"drkr.io/sorana/internal/inference/smartturn"
)

func load(t testing.TB) *smartturn.Detector {
	t.Helper()
	r := inferencetest.Models(t)
	rt, err := ort.Load(r.ONNXRuntime, r.ORTAPIVersion)
	if err != nil {
		t.Fatal(err)
	}
	d, err := smartturn.New(rt, r.Models[config.SmartTurnModel], 2, 2)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	return d
}

// The whole spoken question scores as a complete Turn and its first 30%
// as incomplete, matching the Python reference pipeline.
func TestSmartTurnDecisions(t *testing.T) {
	d := load(t)
	speech, ref := inferencetest.Speech(t), inferencetest.Ref(t)
	for _, c := range []struct {
		name     string
		pcm      []int16
		want     float32
		complete bool
	}{
		{"complete question", speech, ref.SmartTurn.Complete, true},
		{"first 30%", speech[:len(speech)*3/10], ref.SmartTurn.FirstThirty, false},
	} {
		p, err := d.EndOfTurn(c.pcm)
		if err != nil {
			t.Fatal(err)
		}
		if math.Abs(float64(p-c.want)) > 5e-3 {
			t.Errorf("%s: probability %.4f, reference %.4f", c.name, p, c.want)
		}
		if (p > 0.5) != c.complete {
			t.Errorf("%s: probability %.4f, want complete=%v", c.name, p, c.complete)
		}
		t.Logf("%s: %.4f (reference %.4f)", c.name, p, c.want)
	}
}

// Concurrent Sessions share the Detector and get the same scores.
func TestSmartTurnConcurrent(t *testing.T) {
	d := load(t)
	speech := inferencetest.Speech(t)
	want, err := d.EndOfTurn(speech)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			got, err := d.EndOfTurn(speech)
			if err != nil || got != want {
				t.Errorf("concurrent score %v, %v; want %v", got, err, want)
			}
		})
	}
	wg.Wait()
}

func BenchmarkEndOfTurn(b *testing.B) {
	d := load(b)
	speech := inferencetest.Speech(b)
	for b.Loop() {
		if _, err := d.EndOfTurn(speech); err != nil {
			b.Fatal(err)
		}
	}
}
