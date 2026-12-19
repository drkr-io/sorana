package usage

import (
	"slices"
	"strings"
	"time"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/provider/perr"
)

// summaryLocked renders u as a usage.summary, without budgets.
func (l *Ledger) summaryLocked(u usage, elapsed time.Duration) *soranav1.UsageSummary {
	s := &soranav1.UsageSummary{
		ElapsedMs:   ms(elapsed),
		Providers:   l.providerUsage(u),
		Agent:       l.agentUsage(u),
		Speculation: speculationUsage(u.drafts),
	}
	if l.o.Currency == "" {
		return s
	}
	total := 0.0
	for _, p := range s.Providers {
		total += p.GetEstimatedCost().GetAmount()
	}
	for _, a := range s.Agent {
		total += a.GetEstimatedCost().GetAmount()
	}
	s.EstimatedCost = l.estimate(total)
	return s
}

// estimate labels amount as an estimate in the configured currency.
func (l *Ledger) estimate(amount float64) *soranav1.CostEstimate {
	return &soranav1.CostEstimate{Currency: l.o.Currency, Amount: amount}
}

// providerUsage lists u's providers by kind, then name.
func (l *Ledger) providerUsage(u usage) []*soranav1.ProviderUsage {
	ks := sortedKeys(u.prov, key.compare)
	out := make([]*soranav1.ProviderUsage, 0, len(ks))
	for _, k := range ks {
		c := u.prov[k]
		p := &soranav1.ProviderUsage{
			Kind:                protoKind(k.kind),
			Provider:            k.name,
			Requests:            c.requests,
			Retries:             c.retries,
			Errors:              c.errors,
			AudioMs:             ms(c.audio),
			DuplicateAudioMs:    ms(c.dupAudio),
			Characters:          c.chars,
			DuplicateCharacters: c.dupChars,
			SynthesizedMs:       ms(c.synthesized),
			CancelledRequests:   c.cancelled,
			DiscardedAudioMs:    ms(c.discard),
		}
		if pr, ok := l.prices[k]; ok && l.o.Currency != "" {
			p.EstimatedCost = l.estimate(pr.Price.cost(c))
		}
		out = append(out, p)
	}
	return out
}

// agentUsage lists u's Agent models by name.
func (l *Ledger) agentUsage(u usage) []*soranav1.AgentUsage {
	models := sortedKeys(u.agent, strings.Compare)
	out := make([]*soranav1.AgentUsage, 0, len(models))
	for _, m := range models {
		t := u.agent[m]
		a := &soranav1.AgentUsage{
			Model:            m,
			Reports:          t.reports,
			InputTokens:      t.in,
			OutputTokens:     t.out,
			CacheReadTokens:  t.cacheRead,
			CacheWriteTokens: t.cacheWrite,
		}
		if md, ok := l.models[m]; ok && l.o.Currency != "" {
			a.EstimatedCost = l.estimate(md.Price.cost(t))
		}
		out = append(out, a)
	}
	return out
}

// appendBudgets appends one entry per limit b sets for provider k, used
// at c.
func appendBudgets(out []*soranav1.UsageBudget, scope soranav1.BudgetScope, k key, b Budget, p Price, c *counts, enforced bool) []*soranav1.UsageBudget {
	add := func(unit soranav1.BudgetUnit, limit, used float64) {
		out = append(out, &soranav1.UsageBudget{
			Scope: scope, Kind: protoKind(k.kind), Provider: k.name, Unit: unit,
			Limit: limit, Used: used, Enforced: enforced, Exceeded: used >= limit,
		})
	}
	if b.Audio > 0 {
		add(soranav1.BudgetUnit_BUDGET_UNIT_AUDIO_MS, float64(b.Audio.Milliseconds()), float64(c.audio.Milliseconds()))
	}
	if b.Characters > 0 {
		add(soranav1.BudgetUnit_BUDGET_UNIT_CHARACTERS, float64(b.Characters), float64(c.chars))
	}
	if b.Cost > 0 {
		add(soranav1.BudgetUnit_BUDGET_UNIT_COST, b.Cost, p.cost(c))
	}
	return out
}

// tokenBudget is a report-only budget of model's input plus output
// tokens.
func tokenBudget(scope soranav1.BudgetScope, model string, limit uint64, t *tokens) *soranav1.UsageBudget {
	var used uint64
	if t != nil {
		used = t.in + t.out
	}
	return &soranav1.UsageBudget{
		Scope: scope, Provider: model, Unit: soranav1.BudgetUnit_BUDGET_UNIT_TOKENS,
		Limit: float64(limit), Used: float64(used), Exceeded: used >= limit,
	}
}

func protoKind(k perr.Kind) soranav1.ProviderKind {
	switch k {
	case perr.ASR:
		return soranav1.ProviderKind_PROVIDER_KIND_ASR
	case perr.TTS:
		return soranav1.ProviderKind_PROVIDER_KIND_TTS
	}
	return soranav1.ProviderKind_PROVIDER_KIND_UNSPECIFIED
}

func ms(d time.Duration) uint64 { return uint64(max(d, 0).Milliseconds()) }

// sortedKeys returns m's keys in compare's order.
func sortedKeys[K comparable, V any](m map[K]V, compare func(a, b K) int) []K {
	ks := make([]K, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	slices.SortFunc(ks, compare)
	return ks
}
