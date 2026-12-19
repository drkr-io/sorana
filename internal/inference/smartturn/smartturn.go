// Package smartturn runs Smart Turn v3.2, an acoustic end-of-turn model,
// on ONNX Runtime. Its Whisper log-mel features are computed in Go. One
// Detector loads the model once for every Session and bounds how many
// inferences run at once.
package smartturn

import (
	"fmt"

	"drkr.io/sorana/internal/inference/ort"
)

// Detector scores whether a Turn is complete. It implements
// provider.TurnDetector and is safe for concurrent use.
type Detector struct {
	sess *ort.Session
	// workers holds one idle worker per allowed concurrent inference.
	workers chan *worker
}

// worker is one inference slot's memory.
type worker struct {
	features *Extractor
	in       [1]ort.Tensor
	out      [1]ort.Tensor
	prob     [1]float32
}

var inputShape = []int64{1, Mels, Frames}

// New loads the Smart Turn model at path on rt. At most workers
// inferences run at once, each on threads ONNX Runtime threads.
func New(rt *ort.Runtime, path string, workers, threads int) (*Detector, error) {
	if workers < 1 {
		return nil, fmt.Errorf("smartturn: %d workers", workers)
	}
	s, err := rt.NewSession(path, threads)
	if err != nil {
		return nil, fmt.Errorf("smartturn: %w", err)
	}
	d := &Detector{sess: s, workers: make(chan *worker, workers)}
	for range workers {
		d.workers <- &worker{features: NewExtractor()}
	}
	return d, nil
}

// EndOfTurn returns the probability that the Turn whose 16 kHz audio is
// pcm is complete. Only the last 8 s count. It blocks while every worker
// is busy.
func (d *Detector) EndOfTurn(pcm []int16) (float32, error) {
	w := <-d.workers
	defer func() { d.workers <- w }()
	w.in[0] = ort.Tensor{Name: "input_features", Shape: inputShape, Float32: w.features.Features(pcm)}
	w.out[0] = ort.Tensor{Name: "logits", Float32: w.prob[:]}
	if err := d.sess.Run(w.in[:], w.out[:]); err != nil {
		return 0, fmt.Errorf("smartturn: %w", err)
	}
	// The model ends in a sigmoid: its "logits" output is a probability.
	return w.prob[0], nil
}

// Close releases the model; no EndOfTurn may be running.
func (d *Detector) Close() { d.sess.Close() }
