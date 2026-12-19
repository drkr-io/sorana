package config

import (
	"fmt"
	"time"
)

// Speculation configures speculative Drafts. Real speculation is off by
// default: it needs enabled, a non-zero max_drafts, an Agent that
// announces the "drafts" feature, and a turn detector. Shadow-mode
// metrics run whenever telemetry is on and never contact the Agent.
type Speculation struct {
	// Enabled sends Drafts to an Agent that announces "drafts". Each
	// Draft is a paid Agent call on uncommitted text.
	Enabled bool `yaml:"enabled,omitempty"`
	// MaxDrafts caps the Drafts per Session; required with enabled.
	// Once reached, speculation is off for the Session.
	MaxDrafts int `yaml:"max_drafts,omitempty"`
	// MaxDiscardedDrafts caps the discarded Drafts per Session; once
	// reached, speculation is off for the Session. Unlimited when unset.
	MaxDiscardedDrafts int `yaml:"max_discarded_drafts,omitempty"`
	// MaxDraftsPerTurn caps the Drafts per Turn, one live at a time.
	// Default 1.
	MaxDraftsPerTurn int `yaml:"max_drafts_per_turn,omitempty"`
	// PLow is the lower bound of the trigger band (p_low, 0.5] of the
	// turn detector's score. Default 0.3.
	PLow float32 `yaml:"p_low,omitempty"`
	// Presynthesize pre-synthesises the first TTS Segment of a Response
	// to a Draft before it is confirmed; audio thrown away counts as
	// discarded work.
	Presynthesize bool `yaml:"presynthesize,omitempty"`
	// PresynthesizeCap bounds the buffered pre-synthesised audio per
	// Response. Default 5 s.
	PresynthesizeCap time.Duration `yaml:"presynthesize_cap,omitempty"`
	// DayMaxDrafts and DayMaxDiscardedDrafts cap Drafts per UTC day
	// across Sessions, disabling speculation daemon-wide once reached.
	// Enforced only with usage.state_file, otherwise report-only.
	DayMaxDrafts          uint64 `yaml:"day_max_drafts,omitempty"`
	DayMaxDiscardedDrafts uint64 `yaml:"day_max_discarded_drafts,omitempty"`
}

func (c *Config) validateSpeculation(p *problems) {
	s := c.Speculation
	if s.Enabled && s.MaxDrafts == 0 {
		p.add("speculation.max_drafts", "required with speculation.enabled")
	}
	for _, f := range []struct {
		name string
		v    int
	}{
		{"speculation.max_drafts", s.MaxDrafts},
		{"speculation.max_discarded_drafts", s.MaxDiscardedDrafts},
		{"speculation.max_drafts_per_turn", s.MaxDraftsPerTurn},
	} {
		if f.v < 0 {
			p.add(f.name, fmt.Sprintf("%d; must not be negative", f.v))
		}
	}
	if s.PLow < 0 || s.PLow >= 0.5 {
		p.add("speculation.p_low", fmt.Sprintf("%v; must be at least 0 and below 0.5", s.PLow))
	}
	if s.PresynthesizeCap < 0 {
		p.add("speculation.presynthesize_cap", fmt.Sprintf("%v; must be positive", s.PresynthesizeCap))
	}
}
