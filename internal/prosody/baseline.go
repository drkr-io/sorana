package prosody

import "math"

// runningStat is a running mean and population variance. Up to window
// samples it is exact (Welford); beyond, each sample weighs 1/window, an
// exponentially weighted mean and variance, so the baseline stays bounded
// and follows a drifting speaker.
type runningStat struct {
	n        int
	mean     float64
	variance float64
}

func (r *runningStat) add(x float64, window int) {
	r.n++
	alpha := 1 / float64(min(r.n, window))
	d := x - r.mean
	r.mean += alpha * d
	r.variance = (1 - alpha) * (r.variance + alpha*d*d)
}

func (r *runningStat) sd() float64 { return math.Sqrt(r.variance) }

// baseline is the per-Session baseline of each Turn-level feature. It is
// a fixed-size value, so copying it snapshots it.
type baseline struct {
	window int
	turns  int
	stat   [NumFeatures]runningStat
}

// score sets o's z-scores for the features defined in o whose baseline
// holds at least minTurns Turns.
func (b *baseline) score(o *Observation, minTurns int) {
	o.BaselineTurns = b.turns
	for f := range NumFeatures {
		s := &b.stat[f]
		if !o.Valid[f] || s.n < minTurns {
			continue
		}
		o.Z[f] = (o.Raw[f] - s.mean) / max(s.sd(), sdFloor[f])
		o.HasZ[f] = true
	}
}

// update adds o's defined features to the baseline.
func (b *baseline) update(o *Observation) {
	if o.SpeechMs == 0 {
		return
	}
	b.turns++
	for f := range NumFeatures {
		if o.Valid[f] {
			b.stat[f].add(o.Raw[f], b.window)
		}
	}
}
