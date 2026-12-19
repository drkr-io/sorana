package smartturn

import (
	"math"
	"math/cmplx"
)

// Whisper log-mel parameters, as WhisperFeatureExtractor(chunk_length=8)
// computes them for Smart Turn.
const (
	// SampleRate is the input rate.
	SampleRate = 16000
	// Window is the audio scored: the last 8 s of the Turn.
	Window = 8 * SampleRate
	// Mels and Frames shape the features, mel-major: [Mels][Frames].
	Mels   = 80
	Frames = Window / hopLength

	nFFT      = 400
	hopLength = 160
	bins      = nFFT/2 + 1
	melFloor  = 1e-10
)

// Extractor computes Smart Turn's input features: Whisper log-mel
// spectrograms of the last 8 s of a Turn. It ports
// WhisperFeatureExtractor with padding="max_length", do_normalize=True,
// and smart-turn's left zero padding. An Extractor reuses its buffers and
// is not safe for concurrent use.
type Extractor struct {
	signal []float64 // the normalised Window, then reflect padding
	out    []float32 // [Mels][Frames]
	logMel []float64 // [Frames][Mels]
	fft    *fft
	z      []complex128
	window [nFFT]float64
}

// mel is the Slaney-normalised Slaney-scale filter bank (librosa's
// default, as transformers.audio_utils.mel_filter_bank builds it for
// Whisper): filter m is weights over bins [lo, lo+len(weights)).
var mel = melFilters()

type melFilter struct {
	lo      int
	weights []float64
}

// NewExtractor returns an Extractor.
func NewExtractor() *Extractor {
	e := &Extractor{
		signal: make([]float64, Window+nFFT),
		out:    make([]float32, Mels*Frames),
		logMel: make([]float64, Frames*Mels),
		fft:    newFFT(nFFT),
		z:      make([]complex128, nFFT),
	}
	for n := range nFFT {
		// Periodic Hann window.
		e.window[n] = 0.5 - 0.5*math.Cos(2*math.Pi*float64(n)/nFFT)
	}
	return e
}

// Features returns the log-mel features of the last Window samples of
// pcm, 16 kHz, zero-padded at the start when shorter, mel-major
// [Mels][Frames]. The result is overwritten by the next call.
func (e *Extractor) Features(pcm []int16) []float32 {
	if len(pcm) > Window {
		pcm = pcm[len(pcm)-Window:]
	}
	pad := Window - len(pcm)

	// Zero mean, unit variance over the whole padded window.
	var sum float64
	for _, v := range pcm {
		sum += float64(v) / 32768
	}
	mean := sum / Window
	varSum := float64(pad) * mean * mean
	for _, v := range pcm {
		d := float64(v)/32768 - mean
		varSum += d * d
	}
	scale := 1 / math.Sqrt(varSum/Window+1e-7)
	// signal holds the centred STFT input: nFFT/2 reflected samples on
	// each side of the window.
	const half = nFFT / 2
	s := e.signal
	padValue := -mean * scale
	for i := range pad {
		s[half+i] = padValue
	}
	for i, v := range pcm {
		s[half+pad+i] = (float64(v)/32768 - mean) * scale
	}
	for i := 1; i <= half; i++ {
		s[half-i] = s[half+i]
		s[half+Window-1+i] = s[half+Window-1-i]
	}

	// Frames whose samples all fall in the padding (including its
	// reflection) are identical; compute the first one only.
	same := 0
	if pad > half {
		same = (pad-half)/hopLength + 1
		same = min(same, Frames)
	}
	maxLog := math.Inf(-1)
	for t := 0; t < Frames; {
		if t > 0 && t < same {
			copy(e.logMel[t*Mels:(t+1)*Mels], e.logMel[:Mels])
			t++
			continue
		}
		// Two real frames per complex FFT: t in the real part, t+1 in the
		// imaginary part.
		pair := t+1 < Frames
		a := s[t*hopLength : t*hopLength+nFFT]
		for n := range nFFT {
			re := a[n] * e.window[n]
			im := 0.0
			if pair {
				im = s[(t+1)*hopLength+n] * e.window[n]
			}
			e.z[n] = complex(re, im)
		}
		e.fft.transform(e.z)
		maxLog = max(maxLog, e.melFrame(t, pair, false))
		if pair {
			maxLog = max(maxLog, e.melFrame(t+1, true, true))
			t += 2
		} else {
			t++
		}
	}

	// Dynamic range compression and scaling, transposed to mel-major.
	floor := maxLog - 8
	for t := range Frames {
		row := e.logMel[t*Mels : (t+1)*Mels]
		for m, v := range row {
			e.out[m*Frames+t] = float32((max(v, floor) + 4) / 4)
		}
	}
	return e.out
}

// melFrame writes frame t's log10 mel energies from the FFT in e.z and
// returns their maximum. With pair, z holds two real frames: odd selects
// the one in the imaginary part.
func (e *Extractor) melFrame(t int, pair, odd bool) float64 {
	var power [bins]float64
	z := e.z
	for k := range bins {
		v := z[k]
		if pair {
			c := cmplx.Conj(z[(nFFT-k)%nFFT])
			if odd {
				v = (v - c) / 2i
			} else {
				v = (v + c) / 2
			}
		}
		power[k] = real(v)*real(v) + imag(v)*imag(v)
	}
	row := e.logMel[t*Mels : (t+1)*Mels]
	best := math.Inf(-1)
	for m, f := range mel {
		var acc float64
		for i, w := range f.weights {
			acc += w * power[f.lo+i]
		}
		row[m] = math.Log10(max(acc, melFloor))
		best = max(best, row[m])
	}
	return best
}

func hzToMel(f float64) float64 {
	const minLogHz, minLogMel = 1000.0, 15.0
	if f < minLogHz {
		return 3 * f / 200
	}
	return minLogMel + math.Log(f/minLogHz)*(27/math.Log(6.4))
}

func melToHz(m float64) float64 {
	const minLogHz, minLogMel = 1000.0, 15.0
	if m < minLogMel {
		return 200 * m / 3
	}
	return minLogHz * math.Exp(math.Log(6.4)/27*(m-minLogMel))
}

// melFilters builds mel_filter_bank(201, 80, 0, 8000, 16000,
// norm="slaney", mel_scale="slaney").
func melFilters() []melFilter {
	lo, hi := hzToMel(0), hzToMel(SampleRate/2)
	var edges [Mels + 2]float64
	for i := range edges {
		edges[i] = melToHz(lo + (hi-lo)*float64(i)/(Mels+1))
	}
	fs := make([]melFilter, Mels)
	for m := range fs {
		left, centre, right := edges[m], edges[m+1], edges[m+2]
		norm := 2 / (right - left)
		var w []float64
		start := -1
		for k := range bins {
			f := float64(k) * (SampleRate / 2) / (bins - 1)
			down := (f - left) / (centre - left)
			up := (right - f) / (right - centre)
			v := max(0, min(down, up))
			if v <= 0 {
				if start >= 0 {
					break
				}
				continue
			}
			if start < 0 {
				start = k
			}
			w = append(w, v*norm)
		}
		fs[m] = melFilter{lo: max(start, 0), weights: w}
	}
	return fs
}

// fft is a mixed-radix (2, 3, 4, 5) decimation-in-time complex FFT of a
// fixed size.
type fft struct {
	n       int
	factors []int
	tw      []complex128 // tw[i] = exp(-2πi·i/n)
	tmp     []complex128
}

func newFFT(n int) *fft {
	p := &fft{n: n, tw: make([]complex128, n), tmp: make([]complex128, n)}
	for i := range n {
		p.tw[i] = cmplx.Exp(complex(0, -2*math.Pi*float64(i)/float64(n)))
	}
	for m := n; m > 1; {
		for _, r := range []int{4, 2, 3, 5} {
			if m%r == 0 {
				p.factors = append(p.factors, r)
				m /= r
				break
			}
		}
	}
	return p
}

// transform replaces x with its DFT.
func (p *fft) transform(x []complex128) {
	p.rec(p.tmp, x, 0, 1, p.n, 0)
	copy(x, p.tmp)
}

// rec writes the DFT of the n samples in[off], in[off+stride], ... to out.
func (p *fft) rec(out, in []complex128, off, stride, n, fi int) {
	if n == 1 {
		out[0] = in[off]
		return
	}
	r := p.factors[fi]
	m := n / r
	for j := range r {
		p.rec(out[j*m:(j+1)*m], in, off+j*stride, stride*r, m, fi+1)
	}
	step := p.n / n
	var t [5]complex128
	for k := range m {
		for j := range r {
			t[j] = out[j*m+k] * p.tw[j*k*step%p.n]
		}
		for q := range r {
			var acc complex128
			for j := range r {
				acc += t[j] * p.tw[j*q*m*step%p.n]
			}
			out[k+q*m] = acc
		}
	}
}
