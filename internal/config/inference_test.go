package config_test

import (
	"errors"
	"slices"
	"testing"

	"drkr.io/sorana/internal/config"
)

func TestInferenceDefaults(t *testing.T) {
	for _, c := range []struct {
		models    string
		vad, turn string
	}{
		{"", config.VADEnergy, config.TurnNone},
		{"models:\n  enabled: [silero-vad-v6]\n", config.VADSilero, config.TurnNone},
		{"models:\n  enabled: [silero-vad-v6, smart-turn-v3.2]\n", config.VADSilero, config.TurnSmartTurn},
	} {
		cfg, err := config.Parse([]byte(valid + c.models))
		if err != nil {
			t.Fatal(err)
		}
		p := cfg.Providers
		if p.VAD.Kind != c.vad || p.Turn.Kind != c.turn {
			t.Errorf("%q: vad %q, turn %q; want %q, %q", c.models, p.VAD.Kind, p.Turn.Kind, c.vad, c.turn)
		}
		if c.turn == config.TurnSmartTurn && (p.Turn.Workers != config.DefaultTurnWorkers || p.Turn.Threads != config.DefaultTurnThreads) {
			t.Errorf("smart-turn workers %d, threads %d", p.Turn.Workers, p.Turn.Threads)
		}
	}
}

// A detector that needs a model fails validation unless the model is
// enabled, so a config mistake never silently degrades it.
func TestInferenceValidation(t *testing.T) {
	for _, c := range []struct {
		name string
		vad  config.VAD
		turn config.Turn
		want []string
	}{
		{"silero without model", config.VAD{Kind: config.VADSilero}, config.Turn{Kind: config.TurnNone},
			[]string{"providers.vad.kind"}},
		{"smart-turn without model", config.VAD{Kind: config.VADEnergy}, config.Turn{Kind: config.TurnSmartTurn, Workers: 100, Threads: -1},
			[]string{"providers.turn.kind", "providers.turn.workers", "providers.turn.threads"}},
		{"unknown kind", config.VAD{Kind: "webrtc"}, config.Turn{Kind: config.TurnNone},
			[]string{"providers.vad.kind"}},
	} {
		cfg, err := config.Parse([]byte(valid))
		if err != nil {
			t.Fatal(err)
		}
		cfg.Providers.VAD, cfg.Providers.Turn = c.vad, c.turn
		var ve *config.ValidationError
		if err := cfg.Validate(); !errors.As(err, &ve) {
			t.Fatalf("%s: err = %v, want a ValidationError", c.name, err)
		}
		var got []string
		for _, p := range ve.Problems {
			got = append(got, p.Path)
		}
		for _, w := range c.want {
			if !slices.Contains(got, w) {
				t.Errorf("%s: problems %v lack %s", c.name, got, w)
			}
		}
	}
}
