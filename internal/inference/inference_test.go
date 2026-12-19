package inference_test

import (
	"math"
	"testing"

	"drkr.io/sorana/audio"
	"drkr.io/sorana/internal/config"
	"drkr.io/sorana/internal/inference"
	"drkr.io/sorana/internal/inference/inferencetest"
	"drkr.io/sorana/internal/session"
	"drkr.io/sorana/provider"
)

func tone(dbfs float64) audio.Frame {
	f := make(audio.Frame, audio.InFrameSamples)
	a := 32768 * math.Sqrt2 * math.Pow(10, dbfs/20)
	for i := range f {
		f[i] = int16(a * math.Sin(2*math.Pi*200*float64(i)/audio.InRate))
	}
	return f
}

// With no models enabled, frame energy detects voice: loud frames are
// speech, quiet ones are not, and the Session reports degraded mode.
func TestEnergyFallback(t *testing.T) {
	p, err := inference.Build(config.Providers{
		VAD:  config.VAD{Kind: config.VADEnergy},
		Turn: config.Turn{Kind: config.TurnNone},
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := session.Inference{VAD: inference.VADEnergy, Degraded: true}
	if p.Status != want || p.Turn != nil {
		t.Fatalf("status %+v, turn %v; want %+v, none", p.Status, p.Turn, want)
	}
	for _, c := range []struct {
		dbfs   float64
		speech bool
	}{{-20, true}, {-35, true}, {-45, false}, {-70, false}} {
		if got := p.VAD.Speech(tone(c.dbfs)) >= 0.5; got != c.speech {
			t.Errorf("%v dBFS: speech %v, want %v", c.dbfs, got, c.speech)
		}
	}
	if p.VAD.Speech(make(audio.Frame, audio.InFrameSamples)) != 0 {
		t.Error("digital silence scores above 0")
	}
}

func speechChunks(v provider.VAD, sig []int16) (speech int) {
	for len(sig) > 0 {
		n := min(len(sig), audio.InFrameSamples)
		if v.Speech(sig[:n]) >= 0.5 {
			speech++
		}
		sig = sig[n:]
	}
	return speech
}

// Without ONNX Runtime, Silero runs in pure Go and agrees with Silero on
// ONNX Runtime; Smart Turn is unavailable and the mode is degraded.
func TestDegradedWithoutORT(t *testing.T) {
	r := inferencetest.Models(t)
	cfg := config.Providers{
		VAD:  config.VAD{Kind: config.VADSilero},
		Turn: config.Turn{Kind: config.TurnSmartTurn, Workers: 1, Threads: 1},
	}
	full, err := inference.Build(cfg, r, nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := (session.Inference{VAD: inference.VADSilero, TurnDetection: true}); full.Status != want || full.Turn == nil {
		t.Fatalf("with ONNX Runtime: status %+v, want %+v", full.Status, want)
	}
	noORT := *r
	noORT.ONNXRuntime = ""
	degraded, err := inference.Build(cfg, &noORT, nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := (session.Inference{VAD: inference.VADSileroGo, Degraded: true}); degraded.Status != want || degraded.Turn != nil {
		t.Fatalf("without ONNX Runtime: status %+v, want %+v", degraded.Status, want)
	}

	// Each Session gets its own stream: two Sessions scoring the same
	// audio interleaved see what one Session sees alone.
	sig := inferencetest.SileroSignal(t)
	for name, p := range map[string]*inference.Providers{"ORT": full, "pure Go": degraded} {
		f, ok := p.VAD.(provider.VADFactory)
		if !ok {
			t.Fatalf("%s: Silero VAD has no per-Session streams", name)
		}
		alone := speechChunks(f.NewVAD(), sig)
		a, b := f.NewVAD(), f.NewVAD()
		var na, nb int
		for i := 0; i < len(sig); i += audio.InFrameSamples {
			fr := sig[i:min(i+audio.InFrameSamples, len(sig))]
			if a.Speech(fr) >= 0.5 {
				na++
			}
			if b.Speech(fr) >= 0.5 {
				nb++
			}
		}
		if na != alone || nb != alone {
			t.Errorf("%s: interleaved Sessions scored %d and %d speech frames, alone %d", name, na, nb, alone)
		}
		// The fixture holds 2.87 s of speech: 143 frames.
		if alone < 125 || alone > 150 {
			t.Errorf("%s: %d speech frames, want about 143", name, alone)
		}
	}
}
