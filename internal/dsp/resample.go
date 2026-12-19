package dsp

import (
	"fmt"
	"math"

	"drkr.io/sorana/audio"
)

// Resampler filter design. The prototype low-pass passes up to
// resamplePass of the lower Nyquist frequency and reaches resampleStopDB of
// attenuation at that Nyquist frequency, so nothing above it aliases or
// images into the output at more than -resampleStopDB.
const (
	resamplePass   = 0.8
	resampleStopDB = 90.0
	// resampleMaxRatio bounds L and M of the reduced L/M ratio, which keeps
	// the filter small. It covers 8, 12, 16, 24 and 48 kHz in either
	// direction; 44.1 kHz and friends need an arbitrary-ratio resampler.
	resampleMaxRatio = 6
	// coefShift is the fixed-point scale of the filter coefficients. Integer
	// arithmetic keeps the output bit-identical across platforms.
	coefShift = 30
)

// Resampler converts a stream of mono int16 PCM between two rates related by
// a small integer ratio, with a Kaiser-windowed sinc polyphase filter. It
// keeps filter history across calls, so a stream may be fed in chunks of any
// size; reset it at a stream discontinuity. It delays the signal by Delay
// output samples. Process does not allocate. A Resampler is not safe for
// concurrent use.
type Resampler struct {
	in, out int
	up      int       // L: interpolation factor
	down    int       // M: decimation factor
	taps    int       // K: taps per phase
	coef    [][]int32 // per phase, reversed, so a phase is a dot product with work[i:i+taps]
	work    []int16   // taps-1 samples of history, then up to chunk input samples
	next    int       // input index (relative to the current chunk) of the next output
	phase   int       // polyphase branch of the next output
}

// NewResampler returns a Resampler from rate in to rate out, both in Hz.
func NewResampler(in, out int) (*Resampler, error) {
	if in <= 0 || out <= 0 {
		return nil, fmt.Errorf("audio: invalid resampler rates %d -> %d", in, out)
	}
	g := gcd(in, out)
	up, down := out/g, in/g
	if up > resampleMaxRatio || down > resampleMaxRatio {
		return nil, fmt.Errorf("audio: unsupported resampler ratio %d -> %d", in, out)
	}
	r := &Resampler{in: in, out: out, up: up, down: down}
	if up == 1 && down == 1 {
		return r, nil
	}

	// Design the prototype at the intermediate rate up*in.
	high := float64(up * in)
	nyq := float64(min(in, out)) / 2
	pass := resamplePass * nyq
	cutoff := (pass + nyq) / 2 / high          // cycles per sample at the high rate
	width := 2 * math.Pi * (nyq - pass) / high // transition width, radians per sample
	n := int(math.Ceil((resampleStopDB-7.95)/(2.285*width))) + 1
	r.taps = (n + up - 1) / up
	n = r.taps * up
	beta := 0.1102 * (resampleStopDB - 8.7)

	h := make([]float64, n)
	var sum float64
	mid := float64(n-1) / 2
	i0beta := besselI0(beta)
	for i := range h {
		x := float64(i) - mid
		s := 2 * cutoff
		if x != 0 {
			s = math.Sin(2*math.Pi*cutoff*x) / (math.Pi * x)
		}
		ratio := x / mid
		h[i] = s * besselI0(beta*math.Sqrt(1-ratio*ratio)) / i0beta
		sum += h[i]
	}
	// Unity gain at DC for each output sample: the up phases together sum to
	// up.
	scale := float64(up) / sum * (1 << coefShift)

	r.coef = make([][]int32, up)
	for p := range r.coef {
		c := make([]int32, r.taps)
		for j := range c {
			c[j] = int32(math.Round(h[p+(r.taps-1-j)*up] * scale))
		}
		r.coef[p] = c
	}
	chunk := in / 1000 * int(audio.FrameDuration.Milliseconds())
	r.work = make([]int16, r.taps-1, r.taps-1+chunk)
	return r, nil
}

// Delay returns the group delay the Resampler adds, in output samples.
func (r *Resampler) Delay() float64 {
	if r.taps == 0 {
		return 0
	}
	return float64(r.taps*r.up-1) / 2 / float64(r.down)
}

// OutLen returns the most samples Process writes for n input samples.
func (r *Resampler) OutLen(n int) int {
	return (n*r.up + r.down - 1) / r.down
}

// Reset clears the filter history, as at the start of a new stream.
func (r *Resampler) Reset() {
	if r.taps == 0 {
		return
	}
	clear(r.work)
	r.next, r.phase = 0, 0
}

// Process resamples src into dst and returns the number of samples written.
// dst must hold OutLen(len(src)) samples. Whole 20 ms frames in give whole
// 20 ms frames out.
func (r *Resampler) Process(dst, src []int16) int {
	if r.taps == 0 {
		return copy(dst, src)
	}
	if len(dst) < r.OutLen(len(src)) {
		panic("audio: resampler output buffer too small")
	}
	hist := r.taps - 1
	room := cap(r.work) - hist
	n := 0
	for len(src) > 0 {
		c := min(len(src), room)
		w := append(r.work[:hist], src[:c]...)
		src = src[c:]
		for r.next < c {
			x := w[r.next : r.next+r.taps]
			k := r.coef[r.phase][:len(x)]
			var acc int64
			for j, v := range x {
				acc += int64(v) * int64(k[j])
			}
			dst[n] = saturate((acc + 1<<(coefShift-1)) >> coefShift)
			n++
			r.phase += r.down
			r.next += r.phase / r.up
			r.phase %= r.up
		}
		r.next -= c
		copy(r.work[:hist], w[c:])
	}
	return n
}

func saturate(v int64) int16 {
	return int16(max(math.MinInt16, min(math.MaxInt16, v)))
}

// besselI0 is the zeroth-order modified Bessel function of the first kind.
func besselI0(x float64) float64 {
	sum, term := 1.0, 1.0
	q := x * x / 4
	for k := 1.0; term > sum*1e-17; k++ {
		term *= q / (k * k)
		sum += term
	}
	return sum
}

func gcd(a, b int) int {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}
