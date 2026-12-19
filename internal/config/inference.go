package config

import (
	"fmt"
	"slices"
)

// Local inference provider kinds and the manifest models they run.
const (
	// VADSilero is Silero VAD v6, on ONNX Runtime or, without it, in
	// pure Go.
	VADSilero = "silero"
	// VADEnergy is a frame-energy detector: degraded mode, for when the
	// Silero model is not enabled.
	VADEnergy = "energy"
	// TurnSmartTurn is Smart Turn v3.2 on ONNX Runtime.
	TurnSmartTurn = "smart-turn"
	// TurnNone commits Turns on silence and the provider's endpointing
	// hint only.
	TurnNone = "none"

	SileroModel    = "silero-vad-v6"
	SmartTurnModel = "smart-turn-v3.2"

	// DefaultTurnWorkers bounds concurrent Smart Turn inferences.
	DefaultTurnWorkers = 2
	// DefaultTurnThreads is each Smart Turn inference's thread count.
	DefaultTurnThreads = 2
)

// Local inference provider kinds this build implements.
var (
	VADKinds  = []string{VADSilero, VADEnergy}
	TurnKinds = []string{TurnSmartTurn, TurnNone}
)

// VAD configures voice activity detection.
type VAD struct {
	// Kind defaults to silero when its model is enabled, else energy.
	Kind string `yaml:"kind"`
}

// Turn configures the turn detector.
type Turn struct {
	// Kind defaults to smart-turn when its model is enabled, else none.
	Kind string `yaml:"kind"`
	// Workers bounds the inferences running at once across Sessions;
	// DefaultTurnWorkers when unset.
	Workers int `yaml:"workers,omitempty"`
	// Threads is each inference's ONNX Runtime thread count;
	// DefaultTurnThreads when unset.
	Threads int `yaml:"threads,omitempty"`
}

func (c *Config) applyInferenceDefaults() {
	v, t := &c.Providers.VAD, &c.Providers.Turn
	if v.Kind == "" {
		v.Kind = VADEnergy
		if slices.Contains(c.Models.Enabled, SileroModel) {
			v.Kind = VADSilero
		}
	}
	if t.Kind == "" {
		t.Kind = TurnNone
		if slices.Contains(c.Models.Enabled, SmartTurnModel) {
			t.Kind = TurnSmartTurn
		}
	}
	if t.Kind == TurnSmartTurn {
		if t.Workers == 0 {
			t.Workers = DefaultTurnWorkers
		}
		if t.Threads == 0 {
			t.Threads = DefaultTurnThreads
		}
	}
}

func (c *Config) validateInference(p *problems) {
	v, t := c.Providers.VAD, c.Providers.Turn
	validateKind(p, "providers.vad.kind", v.Kind, VADKinds)
	validateKind(p, "providers.turn.kind", t.Kind, TurnKinds)
	if v.Kind == VADSilero && !slices.Contains(c.Models.Enabled, SileroModel) {
		p.add("providers.vad.kind", fmt.Sprintf("%s needs model %s in models.enabled", VADSilero, SileroModel))
	}
	if t.Kind != TurnSmartTurn {
		return
	}
	if !slices.Contains(c.Models.Enabled, SmartTurnModel) {
		p.add("providers.turn.kind", fmt.Sprintf("%s needs model %s in models.enabled", TurnSmartTurn, SmartTurnModel))
	}
	if t.Workers < 1 || t.Workers > 64 {
		p.add("providers.turn.workers", fmt.Sprintf("%d; must be 1 to 64", t.Workers))
	}
	if t.Threads < 1 || t.Threads > 64 {
		p.add("providers.turn.threads", fmt.Sprintf("%d; must be 1 to 64", t.Threads))
	}
}
