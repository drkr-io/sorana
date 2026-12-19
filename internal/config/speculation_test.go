package config_test

import (
	"errors"
	"slices"
	"testing"
	"time"

	"drkr.io/sorana/internal/config"
)

func TestSpeculationConfig(t *testing.T) {
	cfg, err := config.Parse([]byte(valid + `speculation:
  enabled: true
  max_drafts: 20
  max_discarded_drafts: 10
  p_low: 0.25
  presynthesize: true
  presynthesize_cap: 3s
  day_max_drafts: 500
`))
	if err != nil {
		t.Fatal(err)
	}
	s := cfg.Speculation
	if !s.Enabled || s.MaxDrafts != 20 || s.MaxDiscardedDrafts != 10 || s.PLow != 0.25 ||
		!s.Presynthesize || s.PresynthesizeCap != 3*time.Second || s.DayMaxDrafts != 500 {
		t.Fatalf("speculation %+v", s)
	}
}

func TestInvalidSpeculationConfig(t *testing.T) {
	_, err := config.Parse([]byte(valid + `speculation:
  enabled: true
  max_drafts_per_turn: -1
  p_low: 0.5
  presynthesize_cap: -1s
`))
	var ve *config.ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("err = %v, want a ValidationError", err)
	}
	var got []string
	for _, p := range ve.Problems {
		got = append(got, p.Path)
	}
	for _, w := range []string{"speculation.max_drafts", "speculation.max_drafts_per_turn", "speculation.p_low", "speculation.presynthesize_cap"} {
		if !slices.Contains(got, w) {
			t.Errorf("problems %v lack %s", got, w)
		}
	}
}
