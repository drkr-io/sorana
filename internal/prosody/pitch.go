package prosody

import (
	"math"

	"drkr.io/sorana/audio"
)

const (
	// minPitchFloor is the lowest F0 the tracker's window can hold.
	minPitchFloor = 50.0
	// pitchWindow is the YIN analysis window: the last two frames, 40 ms.
	pitchWindow = 2 * audio.InFrameSamples
	// maxLagCap is the longest period, in samples, at minPitchFloor.
	maxLagCap = audio.InRate / int(minPitchFloor)
	// yinThreshold is the cumulative mean normalised difference below
	// which a lag counts as a period. YIN suggests 0.10 to 0.15.
	yinThreshold = 0.15
	// voicingFloorDB is the frame energy below which no pitch is sought.
	voicingFloorDB = -55.0
	// silenceDB is the energy reported for an all-zero block.
	silenceDB = -100.0
	// nucleusProminence is how far, in dB, the energy envelope must rise
	// and then fall around a peak for it to count as a syllable nucleus.
	nucleusProminence = 4.0
)

// pitchTracker estimates F0 with YIN (de Cheveigné and Kawahara, 2002)
// over a sliding window of the last two frames.
type pitchTracker struct {
	rate           float64
	minLag, maxLag int
	w              int // integration window, samples
	buf            [pitchWindow]float64
	cmnd           [maxLagCap + 2]float64
}

func (t *pitchTracker) init(rate int, minHz, maxHz float64) {
	t.rate = float64(rate)
	t.maxLag = min(maxLagCap, int(math.Ceil(t.rate/minHz)))
	t.minLag = max(2, min(t.maxLag-1, int(t.rate/maxHz)))
	// d is computed up to maxLag+1 for the parabolic fit.
	t.w = pitchWindow - t.maxLag - 1
}

// push slides f into the window.
func (t *pitchTracker) push(f audio.Frame) {
	if len(f) > pitchWindow {
		f = f[len(f)-pitchWindow:]
	}
	n := copy(t.buf[:], t.buf[len(f):])
	for i, s := range f {
		t.buf[n+i] = float64(s) / 32768
	}
}

// estimate pushes f and returns the window's F0 in Hz, or false when the
// window is unvoiced.
func (t *pitchTracker) estimate(f audio.Frame) (float64, bool) {
	t.push(f)
	x0 := t.buf[:t.w]
	top := t.maxLag + 1
	sum := 0.0
	t.cmnd[0] = 1
	for tau := 1; tau <= top; tau++ {
		xs := t.buf[tau : tau+t.w]
		d := 0.0
		for j, v := range x0 {
			e := v - xs[j]
			d += e * e
		}
		sum += d
		if sum > 0 {
			t.cmnd[tau] = d * float64(tau) / sum
		} else {
			t.cmnd[tau] = 1
		}
	}
	for tau := t.minLag; tau <= t.maxLag; tau++ {
		if t.cmnd[tau] >= yinThreshold {
			continue
		}
		for tau < t.maxLag && t.cmnd[tau+1] < t.cmnd[tau] {
			tau++
		}
		return t.rate / (float64(tau) + parabola(t.cmnd[tau-1], t.cmnd[tau], t.cmnd[tau+1])), true
	}
	return 0, false
}

// parabola returns the offset, within ±0.5, of the vertex of the parabola
// through (-1, a), (0, b) and (1, c).
func parabola(a, b, c float64) float64 {
	den := a + c - 2*b
	if den <= 0 {
		return 0
	}
	return max(-0.5, min(0.5, (a-c)/(2*den)))
}

// frameEnergy returns the energy of f and of its two halves, in dBFS. The
// halves give the rate envelope a 10 ms step.
func frameEnergy(f audio.Frame) (float64, [2]float64) {
	h := len(f) / 2
	var sums [2]float64
	for i, s := range f {
		v := float64(s)
		sums[min(1, i/max(1, h))] += v * v
	}
	blocks := [2]float64{dbfs(sums[0], h), dbfs(sums[1], len(f)-h)}
	return dbfs(sums[0]+sums[1], len(f)), blocks
}

// dbfs converts a sum of n squared int16 samples to RMS dBFS.
func dbfs(sum float64, n int) float64 {
	if sum == 0 || n == 0 {
		return silenceDB
	}
	return max(silenceDB, 10*math.Log10(sum/float64(n)/(32768*32768)))
}

// peakCounter counts syllable nuclei: peaks of the energy envelope that
// stand out by nucleusProminence on both sides and fall in voiced speech.
type peakCounter struct {
	armed    bool    // rose by the prominence since the last valley
	lo, hi   float64 // valley since the last nucleus; peak since arming
	hiVoiced bool
}

func (p *peakCounter) reset() { *p = peakCounter{lo: math.Inf(1)} }

// add feeds one envelope block and reports whether it completed a
// nucleus.
func (p *peakCounter) add(db float64, voiced bool) bool {
	if !p.armed {
		p.lo = min(p.lo, db)
		if db >= p.lo+nucleusProminence {
			p.armed, p.hi, p.hiVoiced = true, db, voiced
		}
		return false
	}
	if db > p.hi {
		p.hi, p.hiVoiced = db, voiced
	}
	if db > p.hi-nucleusProminence {
		return false
	}
	p.armed, p.lo = false, db
	return p.hiVoiced
}
