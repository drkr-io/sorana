// Package silero runs Silero VAD v6 at 16 kHz, on ONNX Runtime when it is
// available and otherwise in pure Go from the same model file. One Model
// is shared by every Session; each Session gets its own Stream, which
// holds the recurrent state and re-windows 20 ms frames into the model's
// 32 ms chunks.
package silero

import (
	"fmt"
	"math"
	"os"
	"sync"

	"drkr.io/sorana/audio"
	"drkr.io/sorana/internal/inference/ort"
	"drkr.io/sorana/provider"
)

const (
	// Chunk is the samples the model scores at once: 32 ms at 16 kHz.
	Chunk = 512
	// contextSize is the samples of the previous chunk prepended to each
	// chunk.
	contextSize = 64
	inputSize   = contextSize + Chunk
	hidden      = 128
	stateSize   = 2 * hidden
	sampleRate  = 16000
)

// backend scores one chunk: in holds the context and the chunk, state
// the LSTM's h and c; it updates state and returns the speech probability.
type backend interface {
	step(in *[inputSize]float32, state *[stateSize]float32, s *scratch) (float32, error)
}

// Model is a loaded Silero VAD model, shared by Sessions.
type Model struct {
	b backend

	mu     sync.Mutex
	shared *Stream
}

// Load reads the Silero model file for the pure-Go backend.
func Load(path string) (*Model, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("silero: %w", err)
	}
	w, err := newWeights(b)
	if err != nil {
		return nil, err
	}
	return &Model{b: w}, nil
}

// LoadORT loads the Silero model file on ONNX Runtime, single-threaded.
func LoadORT(rt *ort.Runtime, path string) (*Model, error) {
	s, err := rt.NewSession(path, 1)
	if err != nil {
		return nil, fmt.Errorf("silero: %w", err)
	}
	return &Model{b: &ortBackend{s: s}}, nil
}

// Close releases the model; no Stream may be in use.
func (m *Model) Close() {
	if o, ok := m.b.(*ortBackend); ok {
		o.s.Close()
	}
}

// Speech scores frame on one stream shared by every caller. Sessions use
// NewVAD instead, so their streams do not mix.
func (m *Model) Speech(frame audio.Frame) float32 {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.shared == nil {
		m.shared = m.NewStream()
	}
	return m.shared.Speech(frame)
}

// NewVAD returns a Stream, a provider.VAD for one Session.
func (m *Model) NewVAD() provider.VAD { return m.NewStream() }

// NewStream returns a fresh stream of the model.
func (m *Model) NewStream() *Stream { return &Stream{m: m} }

// Stream is one audio stream's Silero state. It is not safe for
// concurrent use.
type Stream struct {
	m       *Model
	in      [inputSize]float32 // context, then the chunk being filled
	n       int                // chunk samples filled
	state   [stateSize]float32
	prob    float32
	scratch scratch
}

// Speech feeds frame and returns the probability of the last full chunk;
// 0 before the first one. A frame may hold any number of samples.
func (s *Stream) Speech(frame audio.Frame) float32 {
	for _, v := range frame {
		s.in[contextSize+s.n] = float32(v) / 32768
		s.n++
		if s.n < Chunk {
			continue
		}
		s.n = 0
		p, err := s.m.b.step(&s.in, &s.state, &s.scratch)
		if err != nil {
			// A failed inference scores silence; the stream keeps going.
			p = 0
		}
		s.prob = p
		copy(s.in[:contextSize], s.in[inputSize-contextSize:])
	}
	return s.prob
}

// ortBackend runs the model on ONNX Runtime.
type ortBackend struct {
	s *ort.Session
}

func (o *ortBackend) step(in *[inputSize]float32, state *[stateSize]float32, sc *scratch) (float32, error) {
	sc.ortIn[0] = ort.Tensor{Name: "input", Shape: inputShape, Float32: in[:]}
	sc.ortIn[1] = ort.Tensor{Name: "state", Shape: stateShape, Float32: state[:]}
	sc.ortIn[2] = ort.Tensor{Name: "sr", Int64: sr16k[:]}
	sc.ortOut[0] = ort.Tensor{Name: "output", Float32: sc.prob[:]}
	sc.ortOut[1] = ort.Tensor{Name: "stateN", Float32: sc.stateN[:]}
	if err := o.s.Run(sc.ortIn[:], sc.ortOut[:]); err != nil {
		return 0, err
	}
	*state = sc.stateN
	return sc.prob[0], nil
}

var (
	inputShape = []int64{1, inputSize}
	stateShape = []int64{2, 1, hidden}
	sr16k      = [1]int64{sampleRate}
)

// scratch is a stream's per-chunk working memory, so scoring a chunk does
// not allocate.
type scratch struct {
	ortIn  [3]ort.Tensor
	ortOut [2]ort.Tensor
	prob   [1]float32
	stateN [stateSize]float32

	padded [inputSize + contextSize]float32
	mag    [stftBins * frames]float32
	enc0   [128 * frames]float32
	enc1   [64 * 2]float32
	enc2   [64]float32
	enc3   [128]float32
	gates  [4 * hidden]float32
}

const (
	nfft     = 256
	hop      = 128
	stftBins = nfft/2 + 1
	// frames is the STFT frames of one padded input.
	frames = (inputSize+contextSize-nfft)/hop + 1
)

// weights are the 16 kHz branch of the model, for the pure-Go backend.
type weights struct {
	stft       []float32 // [2*stftBins][nfft]
	enc        [4]conv
	wih, whh   []float32 // [4*hidden][hidden]
	bih, bhh   []float32 // [4*hidden]
	decW, decB []float32 // [hidden], [1]
}

// conv is a kernel-3, padding-1 Conv1d.
type conv struct {
	w, b          []float32 // [out][in][3], [out]
	in, out, step int
}

func newWeights(model []byte) (*weights, error) {
	ts, err := readInitializers(model)
	if err != nil {
		return nil, err
	}
	get := func(name string, dims ...int64) ([]float32, error) {
		t, ok := ts["16k/"+name]
		if !ok {
			return nil, fmt.Errorf("silero: model lacks 16k/%s", name)
		}
		n := int64(1)
		for _, d := range dims {
			n *= d
		}
		if fmt.Sprint(t.dims) != fmt.Sprint(dims) || int64(len(t.data)) != n {
			return nil, fmt.Errorf("silero: 16k/%s has shape %v, want %v", name, t.dims, dims)
		}
		return t.data, nil
	}
	w := &weights{}
	var errs []error
	must := func(name string, dims ...int64) []float32 {
		d, err := get(name, dims...)
		if err != nil {
			errs = append(errs, err)
		}
		return d
	}
	w.stft = must("stft.forward_basis_buffer", 2*stftBins, 1, nfft)
	shapes := [4][3]int{{stftBins, 128, 1}, {128, 64, 2}, {64, 64, 2}, {64, 128, 1}}
	for i, s := range shapes {
		w.enc[i] = conv{
			w:    must(fmt.Sprintf("encoder.%d.reparam_conv.weight", i), int64(s[1]), int64(s[0]), 3),
			b:    must(fmt.Sprintf("encoder.%d.reparam_conv.bias", i), int64(s[1])),
			in:   s[0],
			out:  s[1],
			step: s[2],
		}
	}
	w.wih = must("decoder.rnn.weight_ih", 4*hidden, hidden)
	w.whh = must("decoder.rnn.weight_hh", 4*hidden, hidden)
	w.bih = must("decoder.rnn.bias_ih", 4*hidden)
	w.bhh = must("decoder.rnn.bias_hh", 4*hidden)
	w.decW = must("decoder.decoder.2.weight", 1, hidden, 1)
	w.decB = must("decoder.decoder.2.bias", 1)
	if len(errs) > 0 {
		return nil, errs[0]
	}
	return w, nil
}

// step runs the 16 kHz branch of the model graph: reflect padding, an
// STFT magnitude by convolution, four Conv1d+ReLU blocks, an LSTM cell
// and a 1x1 Conv1d with a sigmoid.
func (w *weights) step(in *[inputSize]float32, state *[stateSize]float32, s *scratch) (float32, error) {
	// Reflect-pad contextSize samples on the right.
	copy(s.padded[:], in[:])
	for k := range contextSize {
		s.padded[inputSize+k] = in[inputSize-2-k]
	}
	for t := range frames {
		x := s.padded[t*hop : t*hop+nfft]
		for f := range stftBins {
			re := dot(w.stft[f*nfft:(f+1)*nfft], x)
			im := dot(w.stft[(stftBins+f)*nfft:(stftBins+f+1)*nfft], x)
			s.mag[f*frames+t] = float32(math.Sqrt(float64(re*re + im*im)))
		}
	}
	n := w.enc[0].apply(s.mag[:], frames, s.enc0[:])
	n = w.enc[1].apply(s.enc0[:], n, s.enc1[:])
	n = w.enc[2].apply(s.enc1[:], n, s.enc2[:])
	w.enc[3].apply(s.enc2[:], n, s.enc3[:])
	// The decoder reads time step 0 of the encoder output.
	x := s.enc3[:]
	h, c := state[:hidden], state[hidden:]
	for g := range 4 * hidden {
		s.gates[g] = w.bih[g] + w.bhh[g] +
			dot(w.wih[g*hidden:(g+1)*hidden], x) +
			dot(w.whh[g*hidden:(g+1)*hidden], h)
	}
	out := w.decB[0]
	for j := range hidden {
		i := sigmoid(s.gates[j])
		f := sigmoid(s.gates[hidden+j])
		gg := float32(math.Tanh(float64(s.gates[2*hidden+j])))
		o := sigmoid(s.gates[3*hidden+j])
		c[j] = f*c[j] + i*gg
		h[j] = o * float32(math.Tanh(float64(c[j])))
		out += w.decW[j] * max(h[j], 0)
	}
	return sigmoid(out), nil
}

// apply convolves in, cv.in channels of n samples, into out and returns
// the output length; ReLU follows.
func (cv *conv) apply(in []float32, n int, out []float32) int {
	m := (n+2-3)/cv.step + 1
	for o := range cv.out {
		for t := range m {
			acc := cv.b[o]
			base := t*cv.step - 1
			for c := range cv.in {
				k := cv.w[(o*cv.in+c)*3 : (o*cv.in+c)*3+3]
				row := in[c*n : (c+1)*n]
				for j := range 3 {
					if p := base + j; p >= 0 && p < n {
						acc += k[j] * row[p]
					}
				}
			}
			out[o*m+t] = max(acc, 0)
		}
	}
	return m
}

func dot(a, b []float32) float32 {
	var s0, s1, s2, s3 float32
	i := 0
	for ; i+4 <= len(a); i += 4 {
		s0 += a[i] * b[i]
		s1 += a[i+1] * b[i+1]
		s2 += a[i+2] * b[i+2]
		s3 += a[i+3] * b[i+3]
	}
	for ; i < len(a); i++ {
		s0 += a[i] * b[i]
	}
	return s0 + s1 + s2 + s3
}

func sigmoid(x float32) float32 { return float32(1 / (1 + math.Exp(-float64(x)))) }
