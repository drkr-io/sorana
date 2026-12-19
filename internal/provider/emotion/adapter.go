package emotion

import (
	"context"
	"errors"
	"fmt"
	"time"

	"drkr.io/sorana/internal/inference/ort"
	"drkr.io/sorana/internal/models"
)

// ErrTooShort: the speech is shorter than MinSpeech and was not scored.
var ErrTooShort = errors.New("emotion: speech shorter than " + MinSpeech.String())

const (
	minSamples = int(MinSpeech * SampleRate / time.Second)
	maxSamples = int(MaxSpeech * SampleRate / time.Second)
	// The export's tensor names: a normalised-inside float waveform in,
	// softmax scores out.
	inputName  = "wav"
	outputName = "probs"
)

// Options configure Load.
type Options struct {
	// Manifest holds the adapter's entry; the embedded manifest when nil.
	Manifest *models.Manifest
	// Resolved are the files models.Ensure made available at daemon
	// start. The model must be among them.
	Resolved *models.Resolved
	// AcceptedLicenses is models.accept_licenses: entry ID to the SHA-256
	// of the licence text the operator accepted.
	AcceptedLicenses map[string]string
	// Threads is ONNX Runtime's intra-op thread count per inference;
	// 1 when zero.
	Threads int
	// Concurrency caps inferences running at once across Sessions; 1
	// when zero. Further calls wait for a slot.
	Concurrency int
}

// Adapter scores Turns with one shared model session. It is safe for
// concurrent use by every Session of the daemon.
type Adapter struct {
	s     *ort.Session
	slots chan struct{}
}

// Load checks that the operator accepted the model's licence, then loads
// the fetched model on ONNX Runtime. It fails without acceptance even
// when the file is already cached, and runs at daemon start, never
// during a call.
func Load(o Options) (*Adapter, error) {
	man := o.Manifest
	if man == nil {
		man = models.Embedded()
	}
	e := man.Model(ModelID)
	if e == nil {
		return nil, fmt.Errorf("emotion: manifest lacks %s", ModelID)
	}
	if l := e.License; l.Acceptance && o.AcceptedLicenses[ModelID] != l.SHA256 {
		return nil, fmt.Errorf("emotion: %w: %s needs acceptance: read %s, then set models.accept_licenses.%s: %s",
			models.ErrLicense, l.SPDX, l.URL, ModelID, l.SHA256)
	}
	var path string
	if o.Resolved != nil {
		path = o.Resolved.Models[ModelID]
	}
	if path == "" {
		return nil, fmt.Errorf("emotion: %s is not fetched; add it to models.enabled", ModelID)
	}
	rt, err := ort.Load(o.Resolved.ONNXRuntime, o.Resolved.ORTAPIVersion)
	if err != nil {
		return nil, fmt.Errorf("emotion: onnxruntime: %w", err)
	}
	s, err := rt.NewSession(path, max(o.Threads, 1))
	if err != nil {
		return nil, fmt.Errorf("emotion: %s: %w", path, err)
	}
	return &Adapter{s: s, slots: make(chan struct{}, max(o.Concurrency, 1))}, nil
}

// Classify scores one Turn's speech: 16 kHz mono PCM, voiced segments
// only. It runs off the listener's hot path; it waits for a free slot
// until ctx is done, but an inference once started runs to completion.
func (a *Adapter) Classify(ctx context.Context, speech []int16) (Observation, error) {
	if len(speech) < minSamples {
		return Observation{}, ErrTooShort
	}
	speech = speech[max(0, len(speech)-maxSamples):]
	select {
	case a.slots <- struct{}{}:
	case <-ctx.Done():
		return Observation{}, ctx.Err()
	}
	defer func() { <-a.slots }()

	wav := make([]float32, len(speech))
	for i, s := range speech {
		wav[i] = float32(s) / 32768
	}
	o := Observation{Speech: time.Duration(len(speech)) * time.Second / SampleRate}
	in := []ort.Tensor{{Name: inputName, Shape: []int64{1, int64(len(wav))}, Float32: wav}}
	out := []ort.Tensor{{Name: outputName, Float32: o.Scores[:]}}
	if err := a.s.Run(in, out); err != nil {
		return Observation{}, fmt.Errorf("emotion: %w", err)
	}
	return o, nil
}

// Close releases the model session.
func (a *Adapter) Close() { a.s.Close() }
