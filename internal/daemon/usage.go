package daemon

import (
	"context"
	"log/slog"
	"slices"
	"sync"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/clock"
	"drkr.io/sorana/internal/config"
	"drkr.io/sorana/internal/provider/perr"
	"drkr.io/sorana/internal/telemetry"
	"drkr.io/sorana/internal/usage"
)

// Protocol feature flags of usage accounting.
const (
	// featureUsageSummary: the engine sends usage.summary, per Session
	// and daemon-wide.
	featureUsageSummary = "usage.summary"
	// featureUsageReport: the engine takes usage.report.
	featureUsageReport = "usage.report"
	// featureDrafts: the engine sends turn.draft to Sessions that enable
	// speculation, and takes response.start with a draft_revision.
	featureDrafts = "drafts"
)

// newLedger builds the usage Ledger from the config's price table and
// budgets.
func newLedger(cfg *config.Config, clk clock.Clock, log *slog.Logger, tel *telemetry.Telemetry) (*usage.Ledger, error) {
	o := usage.Options{Clock: clk, Log: log, Metrics: tel.Meter()}
	if s := cfg.Speculation; s.Enabled {
		o.Drafts = usage.DraftBudget{
			Session: usage.DraftLimits{Drafts: uint64(max(s.MaxDrafts, 0)), Discarded: uint64(max(s.MaxDiscardedDrafts, 0))},
			Day:     usage.DraftLimits{Drafts: s.DayMaxDrafts, Discarded: s.DayMaxDiscardedDrafts},
		}
	}
	if u := cfg.Usage; u != nil {
		o.Currency, o.StateFile = u.Currency, u.StateFile
		for _, p := range u.Providers {
			kind := perr.ASR
			if p.Kind == "tts" {
				kind = perr.TTS
			}
			o.Providers = append(o.Providers, usage.Provider{
				Kind: kind, Name: p.Provider,
				Price:   usage.Price(p.Price),
				Session: usage.Budget(p.SessionBudget),
				Day:     usage.Budget(p.DayBudget),
			})
		}
		for _, m := range u.Agent {
			o.Agent = append(o.Agent, usage.Model{
				Name: m.Model,
				Price: usage.TokenPrice{MillionInput: m.Price.Input, MillionOutput: m.Price.Output,
					MillionCacheRead: m.Price.CacheRead, MillionCacheWrite: m.Price.CacheWrite},
				SessionTokens: m.SessionTokens, DayTokens: m.DayTokens,
			})
		}
	}
	return usage.New(o)
}

// negotiated reports whether hello announces feature, which this engine
// supports.
func negotiated(hello *soranav1.Hello, feature string) bool {
	return slices.Contains(engineFeatures, feature) && slices.Contains(hello.GetFeatures(), feature)
}

// withheld reports whether c must not be sent m: a usage.summary to an
// Agent that did not announce usage.summary, or a turn.draft to one that
// did not announce drafts (after a resume on a connection without it).
// A Session's withheld message still consumes its seq.
func (c *agentConn) withheld(m *soranav1.EngineMessage) bool {
	return (!c.usageSummary && m.GetUsageSummary() != nil) || (!c.drafts && m.GetTurnDraft() != nil)
}

// summarizeUsage sends the daemon-wide usage.summary, with an empty
// session_id, every usage.SummaryEvery until ctx is done.
func (d *Daemon) summarizeUsage(ctx context.Context) {
	var (
		mu   sync.Mutex
		t    clock.Timer
		tick func()
	)
	tick = func() {
		d.mu.Lock()
		c := d.agent
		d.mu.Unlock()
		if c != nil && c.usageSummary && ctx.Err() == nil {
			c.post(&soranav1.EngineMessage{Payload: &soranav1.EngineMessage_UsageSummary{UsageSummary: d.usage.Summary()}})
		}
		mu.Lock()
		defer mu.Unlock()
		if ctx.Err() == nil {
			t = d.clk.AfterFunc(usage.SummaryEvery, tick)
		}
	}
	mu.Lock()
	t = d.clk.AfterFunc(usage.SummaryEvery, tick)
	mu.Unlock()
	context.AfterFunc(ctx, func() {
		mu.Lock()
		defer mu.Unlock()
		t.Stop()
	})
}
