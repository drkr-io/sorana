// Package inference builds the local voice activity detector and turn
// detector from config: Silero VAD and Smart Turn on ONNX Runtime, or,
// without ONNX Runtime, pure-Go Silero and no turn detector. Without the
// Silero model, an energy detector stands in. Anything short of the
// configured models on ONNX Runtime is degraded mode, logged once at
// start and reported in each Session's capabilities.
package inference

import (
	"fmt"
	"log/slog"
	"math"

	"drkr.io/sorana/audio"
	"drkr.io/sorana/internal/config"
	"drkr.io/sorana/internal/inference/ort"
	"drkr.io/sorana/internal/inference/silero"
	"drkr.io/sorana/internal/inference/smartturn"
	"drkr.io/sorana/internal/models"
	"drkr.io/sorana/internal/session"
	"drkr.io/sorana/provider"
)

// VAD names, as session.Inference reports them.
const (
	VADSilero   = "silero"    // Silero on ONNX Runtime
	VADSileroGo = "silero-go" // Silero in pure Go: degraded
	VADEnergy   = "energy"    // frame energy: degraded
)

// Providers are the built detectors.
type Providers struct {
	VAD provider.VAD
	// Turn is nil without a turn detector.
	Turn provider.TurnDetector
	// Status is what Sessions report in their capabilities.
	Status session.Inference
}

// Build loads the configured detectors. r holds the verified model files;
// nil means none are enabled. A missing or unloadable ONNX Runtime is not
// an error: the detectors degrade.
func Build(cfg config.Providers, r *models.Resolved, log *slog.Logger) (*Providers, error) {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if r == nil {
		r = &models.Resolved{}
	}
	var (
		rt     *ort.Runtime
		ortErr error
	)
	if r.ONNXRuntime != "" {
		rt, ortErr = ort.Load(r.ONNXRuntime, r.ORTAPIVersion)
	}
	p := &Providers{}
	switch cfg.VAD.Kind {
	case config.VADSilero:
		path, ok := r.Models[config.SileroModel]
		if !ok {
			return nil, fmt.Errorf("inference: model %s is not available", config.SileroModel)
		}
		var (
			m   *silero.Model
			err error
		)
		if rt != nil {
			m, err = silero.LoadORT(rt, path)
			p.Status.VAD = VADSilero
		} else {
			m, err = silero.Load(path)
			p.Status.VAD = VADSileroGo
		}
		if err != nil {
			return nil, err
		}
		p.VAD = m
	default:
		p.VAD, p.Status.VAD = Energy{}, VADEnergy
	}
	if cfg.Turn.Kind == config.TurnSmartTurn && rt != nil {
		d, err := smartturn.New(rt, r.Models[config.SmartTurnModel], cfg.Turn.Workers, cfg.Turn.Threads)
		if err != nil {
			return nil, err
		}
		p.Turn, p.Status.TurnDetection = d, true
	}
	p.Status.Degraded = p.Status.VAD != VADSilero ||
		(cfg.Turn.Kind == config.TurnSmartTurn && !p.Status.TurnDetection)

	attrs := []any{"vad", p.Status.VAD, "turn_detection", p.Status.TurnDetection}
	if rt != nil {
		attrs = append(attrs, "onnxruntime", rt.Version())
	}
	switch {
	case ortErr != nil:
		log.Warn("local inference degraded: ONNX Runtime failed to load", append(attrs, "err", ortErr)...)
	case p.Status.VAD == VADEnergy:
		log.Warn("local inference degraded: voice activity is detected by frame energy; enable model "+config.SileroModel, attrs...)
	case p.Status.Degraded:
		log.Warn("local inference degraded: ONNX Runtime is unavailable; Turns commit on silence and the provider's endpointing hint", attrs...)
	default:
		log.Info("local inference", attrs...)
	}
	return p, nil
}

// Energy is the degraded-mode voice activity detector, for when the
// Silero model is not enabled: it scores a frame by its RMS level alone,
// rising linearly from 0 at -50 dBFS to 1 at -30 dBFS, so -40 dBFS sits
// at the 0.5 speech threshold. It cannot tell speech from noise.
type Energy struct{}

// Speech returns the frame's energy score.
func (Energy) Speech(frame audio.Frame) float32 {
	if len(frame) == 0 {
		return 0
	}
	var sum float64
	for _, s := range frame {
		v := float64(s) / 32768
		sum += v * v
	}
	db := 10 * math.Log10(sum/float64(len(frame))+1e-12)
	return float32(min(max((db+50)/20, 0), 1))
}
