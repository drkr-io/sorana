package usage

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	soranav1 "drkr.io/sorana/api/sorana/v1"
)

// DraftBudget caps speculation Drafts per Session and per UTC day. The
// Session enforces its own caps; per-day caps are enforced only with a
// state file, through Account.DraftsSpent, otherwise they only report.
type DraftBudget struct {
	Session, Day DraftLimits
}

// DraftLimits caps Drafts offered and Drafts discarded; zero is
// unlimited.
type DraftLimits struct {
	Drafts, Discarded uint64
}

// drafts counts speculation Drafts.
type drafts struct {
	offered, confirmed, discarded uint64
}

func (d drafts) addTo(t *drafts) {
	t.offered += d.offered
	t.confirmed += d.confirmed
	t.discarded += d.discarded
}

// spent reports whether d has reached any of l's limits.
func (l DraftLimits) spent(d *drafts) bool {
	return (l.Drafts > 0 && d.offered >= l.Drafts) || (l.Discarded > 0 && d.discarded >= l.Discarded)
}

// addDraft adds d to the daemon's, the day's and the Session's Draft
// counts.
func (a *Account) addDraft(d drafts) {
	if a == nil {
		return
	}
	l := a.l
	l.mu.Lock()
	l.rollLocked()
	for _, u := range []usage{l.total, l.today, a.u} {
		d.addTo(u.drafts)
	}
	l.dirtyLocked()
	l.mu.Unlock()
	l.m.recordDrafts(d)
}

// DraftOffered records a Draft sent to the Agent: a paid Agent call on
// uncommitted text.
func (a *Account) DraftOffered() { a.addDraft(drafts{offered: 1}) }

// DraftConfirmed records a Draft its Turn's commit confirmed.
func (a *Account) DraftConfirmed() { a.addDraft(drafts{confirmed: 1}) }

// DraftDiscarded records a Draft thrown away: a wasted Agent call.
func (a *Account) DraftDiscarded() { a.addDraft(drafts{discarded: 1}) }

// DraftsSpent reports whether a per-day Draft cap is spent. Per-day caps
// apply only with a state file.
func (a *Account) DraftsSpent() bool {
	if a == nil || a.l.state == nil {
		return false
	}
	l := a.l
	l.mu.Lock()
	defer l.mu.Unlock()
	l.rollLocked()
	return l.o.Drafts.Day.spent(l.today.drafts)
}

// speculationUsage renders d for usage.summary; nil when no Draft was
// offered.
func speculationUsage(d *drafts) *soranav1.SpeculationUsage {
	if d.offered == 0 {
		return nil
	}
	return &soranav1.SpeculationUsage{DraftsOffered: d.offered, DraftsConfirmed: d.confirmed, DraftsDiscarded: d.discarded}
}

// appendDraftBudgets appends one entry per limit l sets, used at d.
func appendDraftBudgets(out []*soranav1.UsageBudget, scope soranav1.BudgetScope, l DraftLimits, d *drafts, enforced bool) []*soranav1.UsageBudget {
	add := func(unit soranav1.BudgetUnit, limit, used uint64) {
		out = append(out, &soranav1.UsageBudget{
			Scope: scope, Unit: unit, Limit: float64(limit), Used: float64(used),
			Enforced: enforced, Exceeded: used >= limit,
		})
	}
	if l.Drafts > 0 {
		add(soranav1.BudgetUnit_BUDGET_UNIT_DRAFTS, l.Drafts, d.offered)
	}
	if l.Discarded > 0 {
		add(soranav1.BudgetUnit_BUDGET_UNIT_DISCARDED_DRAFTS, l.Discarded, d.discarded)
	}
	return out
}

// Draft outcomes of MetricDrafts.
var draftOutcomes = [3]metric.MeasurementOption{
	metric.WithAttributeSet(attribute.NewSet(attribute.String("outcome", "offered"))),
	metric.WithAttributeSet(attribute.NewSet(attribute.String("outcome", "confirmed"))),
	metric.WithAttributeSet(attribute.NewSet(attribute.String("outcome", "discarded"))),
}

// recordDrafts adds d to the Draft counter.
func (in *instruments) recordDrafts(d drafts) {
	ctx := context.Background()
	for i, n := range [3]uint64{d.offered, d.confirmed, d.discarded} {
		if n > 0 {
			in.drafts.Add(ctx, int64(n), draftOutcomes[i])
		}
	}
}
