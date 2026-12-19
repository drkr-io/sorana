package prosody

import (
	"math"
	"math/rand/v2"
	"testing"

	"drkr.io/sorana/audio"
)

// signal renders n frames of fn, a waveform in [-1, 1] of time in seconds,
// starting at sample offset start.
func signal(n, start int, amp float64, fn func(sec float64) float64) []audio.Frame {
	out := make([]audio.Frame, n)
	for i := range out {
		f := make(audio.Frame, audio.InFrameSamples)
		for j := range f {
			sec := float64(start+i*audio.InFrameSamples+j) / audio.InRate
			f[j] = int16(math.Round(amp * fn(sec)))
		}
		out[i] = f
	}
	return out
}

func sine(f0 float64) func(float64) float64 {
	return func(t float64) float64 { return math.Sin(2 * math.Pi * f0 * t) }
}

// harmonic is a voice-like tone: eight harmonics of f0 falling as 1/k,
// normalised to peak at most 1.
func harmonic(f0 float64) func(float64) float64 {
	return func(t float64) float64 {
		v := 0.0
		for k := 1.0; k <= 8; k++ {
			v += math.Sin(2*math.Pi*k*f0*t+k) / k
		}
		return v / 2.8
	}
}

func silence(n int) []audio.Frame {
	out := make([]audio.Frame, n)
	for i := range out {
		out[i] = make(audio.Frame, audio.InFrameSamples)
	}
	return out
}

func feed(a *Analyzer, frames []audio.Frame, speech bool) {
	for _, f := range frames {
		a.Frame(f, speech)
	}
}

// turnAt feeds one segment of n frames of a harmonic tone at f0 followed by
// the VAD stop's 15 silent frames, and commits it.
func turnAt(a *Analyzer, f0 float64, n int) Observation {
	feed(a, signal(n, 0, 12000, harmonic(f0)), true)
	feed(a, silence(15), false)
	seg := a.segment
	a.EndSegment()
	return a.Commit(seg)
}

func TestPitchKnownF0(t *testing.T) {
	waves := map[string]func(float64) func(float64) float64{"sine": sine, "harmonic": harmonic}
	for name, wave := range waves {
		for _, f0 := range []float64{65, 90, 120, 155, 210, 285, 340, 440} {
			var p pitchTracker
			cfg := Config{}.withDefaults()
			p.init(audio.InRate, cfg.MinPitchHz, cfg.MaxPitchHz)
			for i, f := range signal(30, 0, 10000, wave(f0)) {
				got, ok := p.estimate(f)
				if i < 2 {
					continue // window still holds the zero start
				}
				if !ok {
					t.Fatalf("%s %.0f Hz frame %d: unvoiced", name, f0, i)
				}
				if math.Abs(got-f0)/f0 > 0.02 {
					t.Fatalf("%s %.0f Hz frame %d: got %.2f Hz, beyond 2%%", name, f0, i, got)
				}
			}
		}
	}
}

func TestPitchNoiseIsUnvoiced(t *testing.T) {
	var p pitchTracker
	p.init(audio.InRate, 60, 500)
	rng := rand.New(rand.NewPCG(1, 2))
	voiced := 0
	for _, f := range signal(100, 0, 8000, func(float64) float64 { return 2*rng.Float64() - 1 }) {
		if _, ok := p.estimate(f); ok {
			voiced++
		}
	}
	if voiced > 2 {
		t.Fatalf("white noise voiced in %d of 100 frames", voiced)
	}
}

func TestTurnPitchAndEnergy(t *testing.T) {
	a := New(Config{})
	const amp = 10000.0
	feed(a, signal(50, 0, amp, sine(150)), true)
	a.EndSegment()
	o := a.Commit(0)

	if !o.Valid[PitchMean] || math.Abs(o.Raw[PitchMean]-semitones(150)) > 12*math.Log2(1.02) {
		t.Errorf("pitch mean %.3f st, want %.3f st within 2%%", o.Raw[PitchMean], semitones(150))
	}
	if o.Raw[PitchSD] > 0.1 {
		t.Errorf("pitch sd %.3f st for a steady tone", o.Raw[PitchSD])
	}
	want := 20 * math.Log10(amp/math.Sqrt2/32768)
	if math.Abs(o.Raw[EnergyMean]-want) > 0.2 {
		t.Errorf("energy %.2f dBFS, want %.2f", o.Raw[EnergyMean], want)
	}
	if o.Raw[EnergySD] > 0.2 {
		t.Errorf("energy sd %.2f dB for a steady tone", o.Raw[EnergySD])
	}
	if o.SpeechMs != 1000 || o.VoicedMs < 960 {
		t.Errorf("speech %d ms, voiced %d ms; want 1000 and ≥ 960", o.SpeechMs, o.VoicedMs)
	}
}

func TestRate(t *testing.T) {
	for _, hz := range []float64{3, 4, 5.5} {
		a := New(Config{})
		tone := harmonic(140)
		syllables := func(t float64) float64 {
			env := 0.1 + 0.9*0.5*(1-math.Cos(2*math.Pi*hz*t))
			return env * tone(t)
		}
		feed(a, signal(150, 0, 16000, syllables), true)
		a.EndSegment()
		o := a.Commit(0)
		if !o.Valid[Rate] || math.Abs(o.Raw[Rate]-hz) > 0.5 {
			t.Errorf("%.1f syllables/s: rate %.2f", hz, o.Raw[Rate])
		}
	}
}

func TestPauses(t *testing.T) {
	a := New(Config{})
	tone := harmonic(180)
	feed(a, signal(50, 0, 12000, tone), true)
	feed(a, silence(20), false) // 400 ms: a pause
	feed(a, signal(50, 0, 12000, tone), true)
	feed(a, silence(3), false) // 60 ms: speech time
	feed(a, signal(25, 0, 12000, tone), true)
	feed(a, silence(15), false) // VAD stop hangover: not a pause
	a.EndSegment()
	o := a.Commit(0)

	if o.PauseCount != 1 || o.Raw[PauseMean] != 400 {
		t.Errorf("pauses %d, mean %.0f ms; want 1 of 400 ms", o.PauseCount, o.Raw[PauseMean])
	}
	if o.SpeechMs != 128*frameMs {
		t.Errorf("speech %d ms, want %d", o.SpeechMs, 128*frameMs)
	}
	if want := 20.0 / 148; math.Abs(o.Raw[PauseRatio]-want) > 1e-12 {
		t.Errorf("pause ratio %.4f, want %.4f", o.Raw[PauseRatio], want)
	}
}

// TestCommitFollowsSegments checks that a Commit covers the segments up to
// its own, with the pause between them, and leaves later speech for the
// next Turn, as the listener does with its Turn audio.
func TestCommitFollowsSegments(t *testing.T) {
	a := New(Config{})
	tone := signal(25, 0, 12000, harmonic(200))
	feed(a, tone, true)
	feed(a, silence(15), false)
	a.EndSegment() // segment 0
	feed(a, silence(10), false)
	feed(a, tone, true)
	feed(a, silence(15), false)
	a.EndSegment()           // segment 1
	feed(a, tone[:10], true) // after segment 1: the next Turn
	feed(a, silence(15), false)
	a.EndSegment()          // segment 2
	feed(a, tone[:8], true) // backchannel
	a.DropSegment()

	o := a.Commit(1)
	if o.SpeechMs != 50*frameMs || o.PauseCount != 1 || o.Raw[PauseMean] != 500 {
		t.Errorf("turn: speech %d ms, %d pauses of %.0f ms; want 1000 ms, 1 of 500 ms",
			o.SpeechMs, o.PauseCount, o.Raw[PauseMean])
	}
	if o := a.Commit(2); o.SpeechMs != 10*frameMs {
		t.Errorf("next Turn has %d ms of speech, want %d without the backchannel", o.SpeechMs, 10*frameMs)
	}

	a = New(Config{})
	feed(a, tone, true)
	a.EndSegment()
	feed(a, tone[:10], true)
	a.EndSegment()
	if o := a.Commit(0); o.SpeechMs != 25*frameMs {
		t.Errorf("commit of segment 0 covered %d ms, want %d", o.SpeechMs, 25*frameMs)
	}
	if o := a.Commit(1); o.SpeechMs != 10*frameMs {
		t.Errorf("segment 1 left %d ms, want %d", o.SpeechMs, 10*frameMs)
	}
}

func TestRunningStatExactWithinWindow(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 4))
	var r runningStat
	xs := make([]float64, 40)
	for i := range xs {
		xs[i] = 5 + 2*rng.NormFloat64()
		r.add(xs[i], 50)
	}
	mean, sq := 0.0, 0.0
	for _, x := range xs {
		mean += x
	}
	mean /= float64(len(xs))
	for _, x := range xs {
		sq += (x - mean) * (x - mean)
	}
	if math.Abs(r.mean-mean) > 1e-9 || math.Abs(r.variance-sq/float64(len(xs))) > 1e-9 {
		t.Fatalf("got mean %v var %v, want %v %v", r.mean, r.variance, mean, sq/float64(len(xs)))
	}
}

func TestBaselineConvergesAndFollows(t *testing.T) {
	rng := rand.New(rand.NewPCG(5, 6))
	var r runningStat
	const window = 50
	for range 2000 {
		r.add(5+2*rng.NormFloat64(), window)
	}
	if math.Abs(r.mean-5) > 0.6 || math.Abs(r.sd()-2) > 0.5 {
		t.Fatalf("converged to mean %.2f sd %.2f, want 5 and 2", r.mean, r.sd())
	}
	for range 10 * window {
		r.add(10+2*rng.NormFloat64(), window)
	}
	if math.Abs(r.mean-10) > 0.6 || math.Abs(r.sd()-2) > 0.5 {
		t.Fatalf("after a shift: mean %.2f sd %.2f, want 10 and 2", r.mean, r.sd())
	}
}

// TestZScores runs Turns at a spread of pitches and checks each z-score
// against the mean and deviation of the Turns before it.
func TestZScores(t *testing.T) {
	a := New(Config{})
	pitches := []float64{140, 150, 160, 145, 155, 150, 135, 165}
	var prior []float64
	for i, f0 := range pitches {
		o := turnAt(a, f0, 25)
		if o.BaselineTurns != i {
			t.Fatalf("turn %d: baseline turns %d", i, o.BaselineTurns)
		}
		if o.HasZ[PitchMean] != (i >= 3) {
			t.Fatalf("turn %d: HasZ %v before %d turns", i, o.HasZ[PitchMean], 3)
		}
		if i >= 3 {
			mean, sq := 0.0, 0.0
			for _, x := range prior {
				mean += x
			}
			mean /= float64(len(prior))
			for _, x := range prior {
				sq += (x - mean) * (x - mean)
			}
			sd := max(math.Sqrt(sq/float64(len(prior))), sdFloor[PitchMean])
			if want := (o.Raw[PitchMean] - mean) / sd; math.Abs(o.Z[PitchMean]-want) > 1e-9 {
				t.Fatalf("turn %d: z %.4f, want %.4f", i, o.Z[PitchMean], want)
			}
		}
		prior = append(prior, o.Raw[PitchMean])
	}
	// An octave up stands far out of this baseline.
	if o := turnAt(a, 300, 25); o.Z[PitchMean] < 5 {
		t.Fatalf("octave jump z %.2f", o.Z[PitchMean])
	}
}

func TestReopen(t *testing.T) {
	a := New(Config{})
	for range 4 {
		turnAt(a, 150, 25)
	}
	o := turnAt(a, 150, 25)
	a.Reopen()
	feed(a, signal(25, 0, 12000, harmonic(150)), true)
	a.EndSegment()
	r := a.Commit(a.segment - 1)
	if r.BaselineTurns != o.BaselineTurns {
		t.Errorf("reopened Turn scored against %d turns, want %d", r.BaselineTurns, o.BaselineTurns)
	}
	if r.SpeechMs != 50*frameMs || r.PauseCount != 1 || r.Raw[PauseMean] != 300 {
		t.Errorf("reopened Turn: speech %d ms, %d pauses of %.0f ms; want 1000 ms, 1 of 300 ms",
			r.SpeechMs, r.PauseCount, r.Raw[PauseMean])
	}
	a.Reopen()
	a.Reopen() // at most once per Commit
	if a.base.turns != o.BaselineTurns {
		t.Errorf("baseline turns %d after reopen, want %d", a.base.turns, o.BaselineTurns)
	}
}

func TestProto(t *testing.T) {
	a := New(Config{})
	for range 3 {
		turnAt(a, 150, 25)
	}
	o := turnAt(a, 150, 25)
	m := o.Proto("t1", 2)
	if m.GetTurnId() != "t1" || m.GetRevision() != 2 || m.GetBaselineTurns() != 3 {
		t.Fatalf("header %v", m)
	}
	seen := 0
	for _, p := range m.GetFeatures() {
		f := Feature(p.GetKind() - 1)
		if !o.Valid[f] || p.GetValue() != o.Raw[f] || (p.Z != nil) != o.HasZ[f] {
			t.Errorf("%v: %v", f, p)
		}
		seen++
	}
	// No pause: PauseMean is undefined and omitted.
	if seen != int(NumFeatures)-1 {
		t.Errorf("%d features, want %d", seen, NumFeatures-1)
	}
}

func TestFramePathDoesNotAllocate(t *testing.T) {
	a := New(Config{})
	voiced := signal(25, 0, 12000, harmonic(150))
	quiet := silence(15)
	turnAt(a, 150, 25)
	i := 0
	n := testing.AllocsPerRun(500, func() {
		a.Frame(voiced[i%len(voiced)], true)
		a.Frame(quiet[i%len(quiet)], false)
		if i%20 == 19 {
			a.EndSegment()
			o := a.Commit(a.segment - 1)
			if i%40 == 39 {
				a.Reopen()
			}
			_ = o
		}
		i++
	})
	if n != 0 {
		t.Fatalf("%v allocations per frame", n)
	}
}

func BenchmarkFrame(b *testing.B) {
	a := New(Config{})
	frames := signal(50, 0, 12000, harmonic(150))
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		a.Frame(frames[i%len(frames)], true)
	}
}
