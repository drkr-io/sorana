// Package emotion is the optional emotion2vec+ base adapter. It scores a
// committed Turn's speech over nine emotion categories with a pinned
// community ONNX export of the model, run on ONNX Runtime.
//
// The adapter is off by default. Its weights are under the FunASR Model
// License, so the manifest marks the entry as needing acceptance: the
// model is fetched only after the operator sets
// models.accept_licenses.emotion2vec-plus-base to the SHA-256 of the
// licence text, and Load refuses to run it otherwise. A Session with the
// adapter announces the emotion_inference capability so the Agent can
// disclose it.
//
// Scores are the model's own softmax outputs. They are uncalibrated
// observations, never probabilities or facts, and are kept apart from the
// pure-Go prosody features: the adapter never reads or writes them.
package emotion

import "time"

const (
	// ModelID is the adapter's manifest entry.
	ModelID = "emotion2vec-plus-base"
	// Capability is the effective capability a Session announces when the
	// adapter is enabled.
	Capability = "emotion_inference"
	// SampleRate is the model's input rate, the inbound audio rate.
	SampleRate = 16000
	// MinSpeech is the shortest speech scored; shorter Turns carry too
	// little signal.
	MinSpeech = 500 * time.Millisecond
	// MaxSpeech bounds the speech scored per Turn, and so the CPU cost
	// (about 0.9 s on one thread for 8 s); a longer Turn is scored over
	// its last MaxSpeech.
	MaxSpeech = 10 * time.Second
)

// NumLabels is the number of categories the model scores.
const NumLabels = 9

// Labels names the categories in the model's output order.
var Labels = [NumLabels]string{
	"angry", "disgusted", "fearful", "happy", "neutral", "other", "sad", "surprised", "unknown",
}

// Observation is the adapter's scoring of one Turn's speech.
type Observation struct {
	// Scores holds each category's score, indexed like Labels. The scores
	// sum to about 1 but are not calibrated probabilities.
	Scores [NumLabels]float32
	// Speech is the duration of the speech scored.
	Speech time.Duration
}
