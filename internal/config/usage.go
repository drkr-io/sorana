package config

import (
	"fmt"
	"path/filepath"
	"slices"
	"time"
)

// Usage holds the optional price table and budgets. Usage is always
// accounted and reported; this section only prices it and caps it.
type Usage struct {
	// Currency of every price, an ISO 4217 code such as EUR. Required
	// once any price is set. Amounts are always labelled estimates.
	Currency string `yaml:"currency,omitempty"`
	// StateFile, if set, keeps the current UTC day's totals (JSON, mode
	// 0600, replaced atomically) so per-day provider budgets are
	// enforced across restarts. Without it they are report-only.
	StateFile string `yaml:"state_file,omitempty"`
	// Providers prices and caps configured providers.
	Providers []UsageProvider `yaml:"providers,omitempty"`
	// Agent prices Agent models and sets their report-only token
	// budgets, for usage.report.
	Agent []UsageModel `yaml:"agent,omitempty"`
}

// UsageProvider is one provider's prices and budgets.
type UsageProvider struct {
	// Kind is asr or tts.
	Kind string `yaml:"kind"`
	// Provider is the provider's name: its name, or its kind when unset.
	Provider string `yaml:"provider"`
	Price    Price  `yaml:"price,omitempty"`
	// SessionBudget is enforced: once a Session reaches it, the segment
	// in flight finishes and the provider counts as exhausted for the
	// Session.
	SessionBudget Budget `yaml:"session_budget,omitempty"`
	// DayBudget caps the UTC day across Sessions: enforced with
	// usage.state_file, report-only without.
	DayBudget Budget `yaml:"day_budget,omitempty"`
}

// Price is a provider's price list. Retries are billed like first
// requests.
type Price struct {
	AudioMinute       float64 `yaml:"audio_minute,omitempty"`
	MillionCharacters float64 `yaml:"million_characters,omitempty"`
	Request           float64 `yaml:"request,omitempty"`
}

// Budget caps a provider's use, duplicates included; zero fields are
// unlimited. Audio applies to ASR, characters to TTS; cost needs a price.
type Budget struct {
	Audio      time.Duration `yaml:"audio,omitempty"`
	Characters uint64        `yaml:"characters,omitempty"`
	Cost       float64       `yaml:"cost,omitempty"`
}

// UsageModel is one Agent model's prices and token budgets, which are
// report-only.
type UsageModel struct {
	Model string     `yaml:"model"`
	Price TokenPrice `yaml:"price,omitempty"`
	// SessionTokens and DayTokens cap input plus output tokens.
	SessionTokens uint64 `yaml:"session_tokens,omitempty"`
	DayTokens     uint64 `yaml:"day_tokens,omitempty"`
}

// TokenPrice is an Agent model's price per million tokens.
type TokenPrice struct {
	Input      float64 `yaml:"million_input_tokens,omitempty"`
	Output     float64 `yaml:"million_output_tokens,omitempty"`
	CacheRead  float64 `yaml:"million_cache_read_tokens,omitempty"`
	CacheWrite float64 `yaml:"million_cache_write_tokens,omitempty"`
}

func (p Price) set() bool { return p.AudioMinute != 0 || p.MillionCharacters != 0 || p.Request != 0 }
func (p TokenPrice) set() bool {
	return p.Input != 0 || p.Output != 0 || p.CacheRead != 0 || p.CacheWrite != 0
}

func (c *Config) validateUsage(p *problems) {
	u := c.Usage
	if u == nil {
		return
	}
	if u.StateFile != "" && !filepath.IsAbs(u.StateFile) {
		p.add("usage.state_file", fmt.Sprintf("%q is not an absolute path", u.StateFile))
	}
	if u.Currency != "" && !isCurrency(u.Currency) {
		p.add("usage.currency", fmt.Sprintf("%q is not an ISO 4217 code such as EUR", u.Currency))
	}
	priced := false
	known := map[string][]string{"asr": c.providerNames("asr"), "tts": c.providerNames("tts")}
	seen := map[[2]string]bool{}
	for i, e := range u.Providers {
		at := fmt.Sprintf("usage.providers[%d]", i)
		names, ok := known[e.Kind]
		switch {
		case !ok:
			p.add(at+".kind", fmt.Sprintf("%q; use asr or tts", e.Kind))
		case !slices.Contains(names, e.Provider):
			p.add(at+".provider", fmt.Sprintf("no %s provider named %q", e.Kind, e.Provider))
		case seen[[2]string{e.Kind, e.Provider}]:
			p.add(at+".provider", fmt.Sprintf("duplicate entry for %s provider %q", e.Kind, e.Provider))
		}
		seen[[2]string{e.Kind, e.Provider}] = true
		validatePrice(p, at+".price", e.Price.AudioMinute, e.Price.MillionCharacters, e.Price.Request)
		priced = priced || e.Price.set()
		for _, b := range []struct {
			at string
			b  Budget
		}{{at + ".session_budget", e.SessionBudget}, {at + ".day_budget", e.DayBudget}} {
			switch {
			case b.b.Audio < 0:
				p.add(b.at+".audio", "must not be negative")
			case b.b.Audio > 0 && e.Kind == "tts":
				p.add(b.at+".audio", "applies to asr; cap tts by characters")
			}
			if b.b.Characters > 0 && e.Kind == "asr" {
				p.add(b.at+".characters", "applies to tts; cap asr by audio")
			}
			switch {
			case b.b.Cost < 0:
				p.add(b.at+".cost", "must not be negative")
			case b.b.Cost > 0 && !e.Price.set():
				p.add(b.at+".cost", "needs a price")
			}
		}
	}
	models := map[string]bool{}
	for i, m := range u.Agent {
		at := fmt.Sprintf("usage.agent[%d]", i)
		switch {
		case m.Model == "":
			p.add(at+".model", "required")
		case models[m.Model]:
			p.add(at+".model", fmt.Sprintf("duplicate model %q", m.Model))
		}
		models[m.Model] = true
		validatePrice(p, at+".price", m.Price.Input, m.Price.Output, m.Price.CacheRead, m.Price.CacheWrite)
		priced = priced || m.Price.set()
	}
	if priced && u.Currency == "" {
		p.add("usage.currency", "required with prices")
	}
}

func validatePrice(p *problems, at string, vs ...float64) {
	for _, v := range vs {
		if v < 0 {
			p.add(at, "prices must not be negative")
			return
		}
	}
}

// providerNames lists the names of the configured providers of kind,
// failover alternatives included.
func (c *Config) providerNames(kind string) []string {
	ps := c.Providers
	var names []string
	if kind == "asr" {
		names = append(names, ps.ASR.ProviderName())
		for _, f := range ps.ASR.Failover {
			names = append(names, f.ProviderName())
		}
		return names
	}
	names = append(names, ps.TTS.ProviderName())
	for _, f := range ps.TTS.Failover {
		names = append(names, f.ProviderName())
	}
	return names
}

func isCurrency(s string) bool {
	if len(s) != 3 {
		return false
	}
	for _, r := range s {
		if r < 'A' || r > 'Z' {
			return false
		}
	}
	return true
}
