// Package usage accounts provider and Agent usage and enforces budgets.
//
// A Ledger holds in-memory aggregates for the whole daemon, for each
// running Session (an Account) and for the current UTC day, per provider
// and per Agent model. It is the reliability policy's Meter: the policy
// records every provider request and asks before each one whether a
// budget is spent. Per-Session provider budgets are always enforced;
// per-day provider budgets only when a state file keeps the day's totals
// across restarts, otherwise they are report-only. Agent-token budgets
// are always report-only.
//
// Amounts come from the operator's price table and are estimates: Sorana
// never claims to know a bill or a remaining quota.
package usage

import (
	"cmp"
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/metric"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/clock"
	"drkr.io/sorana/internal/provider/perr"
	"drkr.io/sorana/internal/provider/policy"
)

// SummaryEvery is the interval of usage.summary.
const SummaryEvery = time.Minute

// Options configures a Ledger.
type Options struct {
	// Clock defaults to the wall clock. Days are UTC days on it.
	Clock clock.Clock
	// Currency of every price; empty without a price table.
	Currency string
	// Providers holds prices and budgets per provider.
	Providers []Provider
	// Agent holds prices and token budgets per Agent model.
	Agent []Model
	// StateFile, if set, keeps the day's totals and enforces per-day
	// provider budgets.
	StateFile string
	// Log receives a line per ended Session and state-file failures; nil
	// discards them.
	Log *slog.Logger
	// Metrics records the usage counters; nil records none.
	Metrics metric.Meter
	// Drafts caps speculation Drafts.
	Drafts DraftBudget
}

// Provider is one provider's prices and budgets.
type Provider struct {
	Kind perr.Kind
	Name string
	// Price, per unit of use.
	Price Price
	// Session and Day are the budgets; zero fields are unlimited.
	Session, Day Budget
}

// Price is a provider's price list. Retries are billed like first
// requests.
type Price struct {
	AudioMinute       float64
	MillionCharacters float64
	Request           float64
}

// Budget caps a provider's use; a zero field is unlimited. Duplicates
// count.
type Budget struct {
	Audio      time.Duration
	Characters uint64
	// Cost is in the price table's currency.
	Cost float64
}

// Model is one Agent model's prices and token budgets.
type Model struct {
	Name  string
	Price TokenPrice
	// SessionTokens and DayTokens cap input plus output tokens, report
	// only; zero is unlimited.
	SessionTokens, DayTokens uint64
}

// TokenPrice is an Agent model's price list.
type TokenPrice struct {
	MillionInput, MillionOutput, MillionCacheRead, MillionCacheWrite float64
}

// key names a provider.
type key struct {
	kind perr.Kind
	name string
}

func (k key) compare(o key) int {
	return cmp.Or(cmp.Compare(k.kind, o.kind), cmp.Compare(k.name, o.name))
}

// counts is one provider's usage. Audio and characters include
// duplicates.
type counts struct {
	requests, retries, errors, cancelled  uint64
	audio, dupAudio, synthesized, discard time.Duration
	chars, dupChars                       uint64
}

// tokens is one Agent model's reported usage.
type tokens struct {
	reports, in, out, cacheRead, cacheWrite uint64
}

// usage is a set of aggregates: the daemon's, a Session's or a day's.
type usage struct {
	prov   map[key]*counts
	agent  map[string]*tokens
	drafts *drafts
}

func newUsage() usage {
	return usage{prov: map[key]*counts{}, agent: map[string]*tokens{}, drafts: &drafts{}}
}

func (u usage) counts(k key) *counts {
	c := u.prov[k]
	if c == nil {
		c = &counts{}
		u.prov[k] = c
	}
	return c
}

func (u usage) tokens(model string) *tokens {
	t := u.agent[model]
	if t == nil {
		t = &tokens{}
		u.agent[model] = t
	}
	return t
}

// Ledger is the daemon's usage accounting. It is safe for concurrent use;
// a nil *Ledger records nothing.
type Ledger struct {
	o      Options
	start  time.Time
	prices map[key]Provider
	models map[string]Model
	m      *instruments

	mu       sync.Mutex
	total    usage
	accounts map[string]*Account
	day      string
	today    usage

	state *stateFile
}

var _ policy.Meter = (*Ledger)(nil)

// New returns a Ledger. With a state file it loads the day's totals, if
// the file is from the current UTC day, and starts writing them; Close
// stops that.
func New(o Options) (*Ledger, error) {
	if o.Clock == nil {
		o.Clock = clock.Real()
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	m, err := newInstruments(o.Metrics)
	if err != nil {
		return nil, err
	}
	l := &Ledger{
		o:        o,
		start:    o.Clock.Now(),
		prices:   map[key]Provider{},
		models:   map[string]Model{},
		m:        m,
		total:    newUsage(),
		accounts: map[string]*Account{},
		day:      dayOf(o.Clock.Now()),
		today:    newUsage(),
	}
	for _, p := range o.Providers {
		l.prices[key{p.Kind, p.Name}] = p
	}
	for _, a := range o.Agent {
		l.models[a.Name] = a
	}
	if o.StateFile != "" {
		l.state = newStateFile(o.StateFile, o.Log, l.snapshot)
		if err := l.state.load(l.day, l.today); err != nil {
			return nil, err
		}
		l.state.start()
	}
	return l, nil
}

// Close writes the day's totals a last time and stops writing them.
func (l *Ledger) Close() error {
	if l == nil || l.state == nil {
		return nil
	}
	return l.state.close()
}

func dayOf(t time.Time) string { return t.UTC().Format(time.DateOnly) }

// rollLocked starts a new day's totals once the UTC day has changed.
func (l *Ledger) rollLocked() {
	d := dayOf(l.o.Clock.Now())
	if d == l.day {
		return
	}
	l.day, l.today = d, newUsage()
	l.dirtyLocked()
}

// dirtyLocked schedules a write of the day's totals.
func (l *Ledger) dirtyLocked() {
	if l.state != nil {
		l.state.save()
	}
}

// Open starts the Session's Account. A nil Ledger returns a nil Account,
// which records nothing.
func (l *Ledger) Open(session string) *Account {
	if l == nil {
		return nil
	}
	a := &Account{l: l, id: session, start: l.o.Clock.Now(), u: newUsage()}
	l.mu.Lock()
	l.accounts[session] = a
	l.mu.Unlock()
	return a
}

// apply adds f's change to provider k of the daemon's, the day's and the
// Session's aggregates, and marks the day dirty.
func (l *Ledger) applyLocked(a *Account, k key, f func(*counts)) {
	l.rollLocked()
	f(l.total.counts(k))
	f(l.today.counts(k))
	if a != nil {
		f(a.u.counts(k))
	}
	l.dirtyLocked()
}

// Record takes one provider request of a Session; see policy.Meter.
// A request is an ASR request or a TTS text write that is not the retry;
// the retry's audio or characters are duplicates.
func (l *Ledger) Record(session string, e policy.Event) {
	if l == nil {
		return
	}
	k := key{e.Kind, e.Provider}
	l.mu.Lock()
	a := l.accounts[session]
	if a != nil {
		a.pin(k)
	}
	var d counts
	switch {
	case e.Retry:
		d.retries = 1
		d.dupAudio, d.dupChars = e.Audio, uint64(e.Chars)
	case e.Kind == perr.ASR || e.Chars > 0:
		d.requests = 1
		d.dupAudio = e.Duplicate
	}
	if e.Err != nil {
		d.errors = 1
	}
	d.audio, d.chars = e.Audio, uint64(e.Chars)
	l.applyLocked(a, k, d.addTo)
	l.mu.Unlock()
	l.m.record(k, d)
}

func (d counts) addTo(c *counts) {
	c.requests += d.requests
	c.retries += d.retries
	c.errors += d.errors
	c.cancelled += d.cancelled
	c.audio += d.audio
	c.dupAudio += d.dupAudio
	c.synthesized += d.synthesized
	c.discard += d.discard
	c.chars += d.chars
	c.dupChars += d.dupChars
}

// Spent reports whether the Session's or, with a state file, the day's
// budget for the provider is spent; see policy.Meter.
func (l *Ledger) Spent(session string, kind perr.Kind, provider string) bool {
	if l == nil {
		return false
	}
	k := key{kind, provider}
	p, ok := l.prices[k]
	if !ok {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if a := l.accounts[session]; a != nil {
		if c := a.u.prov[k]; c != nil && p.Session.spent(c, p.Price) {
			return true
		}
	}
	if l.state == nil {
		return false
	}
	l.rollLocked()
	c := l.today.prov[k]
	return c != nil && p.Day.spent(c, p.Price)
}

// spent reports whether c has reached any of b's limits.
func (b Budget) spent(c *counts, p Price) bool {
	return (b.Audio > 0 && c.audio >= b.Audio) ||
		(b.Characters > 0 && c.chars >= b.Characters) ||
		(b.Cost > 0 && p.cost(c) >= b.Cost)
}

func (p Price) cost(c *counts) float64 {
	return c.audio.Minutes()*p.AudioMinute +
		float64(c.chars)/1e6*p.MillionCharacters +
		float64(c.requests+c.retries)*p.Request
}

func (p TokenPrice) cost(t *tokens) float64 {
	return (float64(t.in)*p.MillionInput + float64(t.out)*p.MillionOutput +
		float64(t.cacheRead)*p.MillionCacheRead + float64(t.cacheWrite)*p.MillionCacheWrite) / 1e6
}

// Summary is the daemon-wide usage.summary: usage since the daemon
// started, with the day's budgets.
func (l *Ledger) Summary() *soranav1.UsageSummary {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.rollLocked()
	s := l.summaryLocked(l.total, l.o.Clock.Now().Sub(l.start))
	for _, k := range sortedKeys(l.prices, key.compare) {
		p := l.prices[k]
		c := l.today.prov[k]
		if c == nil {
			c = &counts{}
		}
		s.Budgets = appendBudgets(s.Budgets, soranav1.BudgetScope_BUDGET_SCOPE_DAY, k, p.Day, p.Price, c, l.state != nil)
	}
	for _, m := range sortedKeys(l.models, strings.Compare) {
		if n := l.models[m].DayTokens; n > 0 {
			s.Budgets = append(s.Budgets, tokenBudget(soranav1.BudgetScope_BUDGET_SCOPE_DAY, m, n, l.today.agent[m]))
		}
	}
	s.Budgets = appendDraftBudgets(s.Budgets, soranav1.BudgetScope_BUDGET_SCOPE_DAY, l.o.Drafts.Day, l.today.drafts, l.state != nil)
	return s
}

// Account is one Session's usage. Its methods are safe for concurrent
// use; a nil *Account records nothing.
type Account struct {
	l     *Ledger
	id    string
	start time.Time

	// Guarded by l.mu.
	u      usage
	pinned [3]string // provider of each perr.Kind, from its requests
	closed bool
}

// pin remembers the Session's provider of k's kind: the policy pins one
// per kind for the Session's life.
func (a *Account) pin(k key) {
	if int(k.kind) < len(a.pinned) {
		a.pinned[k.kind] = k.name
	}
}

func (a *Account) key(kind perr.Kind) key {
	k := key{kind: kind}
	if int(kind) < len(a.pinned) {
		k.name = a.pinned[kind]
	}
	return k
}

func (a *Account) add(kind perr.Kind, d counts) {
	if a == nil {
		return
	}
	a.l.mu.Lock()
	k := a.key(kind)
	a.l.applyLocked(a, k, d.addTo)
	a.l.mu.Unlock()
	a.l.m.record(k, d)
}

// Synthesized records TTS audio received.
func (a *Account) Synthesized(d time.Duration) {
	a.add(perr.TTS, counts{synthesized: d})
}

// Discarded records paid work thrown away: TTS audio never published, or
// ASR audio whose transcript went unused.
func (a *Account) Discarded(kind perr.Kind, d time.Duration) {
	if d > 0 {
		a.add(kind, counts{discard: d})
	}
}

// Cancelled records a request cancelled before it finished.
func (a *Account) Cancelled(kind perr.Kind) {
	a.add(kind, counts{cancelled: 1})
}

// Report takes the Agent's usage.report. It is informational: token
// budgets are never enforced.
func (a *Account) Report(r *soranav1.UsageReport) {
	if a == nil || r == nil {
		return
	}
	d := tokens{reports: 1, in: r.GetInputTokens(), out: r.GetOutputTokens(),
		cacheRead: r.GetCacheReadTokens(), cacheWrite: r.GetCacheWriteTokens()}
	l := a.l
	l.mu.Lock()
	l.rollLocked()
	for _, u := range []usage{l.total, l.today, a.u} {
		d.addTo(u.tokens(r.GetModel()))
	}
	l.dirtyLocked()
	l.mu.Unlock()
	l.m.recordTokens(r.GetModel(), d)
}

func (d tokens) addTo(t *tokens) {
	t.reports += d.reports
	t.in += d.in
	t.out += d.out
	t.cacheRead += d.cacheRead
	t.cacheWrite += d.cacheWrite
}

// Summary is the Session's usage.summary: its usage since it started,
// with its budgets. final marks the summary at Session end.
func (a *Account) Summary(final bool) *soranav1.UsageSummary {
	if a == nil {
		return nil
	}
	l := a.l
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.summaryLocked(a.u, l.o.Clock.Now().Sub(a.start))
	s.Final = final
	for _, k := range sortedKeys(l.prices, key.compare) {
		p := l.prices[k]
		c := a.u.prov[k]
		if c == nil {
			c = &counts{}
		}
		s.Budgets = appendBudgets(s.Budgets, soranav1.BudgetScope_BUDGET_SCOPE_SESSION, k, p.Session, p.Price, c, true)
	}
	for _, m := range sortedKeys(l.models, strings.Compare) {
		if n := l.models[m].SessionTokens; n > 0 {
			s.Budgets = append(s.Budgets, tokenBudget(soranav1.BudgetScope_BUDGET_SCOPE_SESSION, m, n, a.u.agent[m]))
		}
	}
	s.Budgets = appendDraftBudgets(s.Budgets, soranav1.BudgetScope_BUDGET_SCOPE_SESSION, l.o.Drafts.Session, a.u.drafts, true)
	return s
}

// Close ends the Account: it logs the Session's usage, and the Session's
// budgets no longer apply. A second call does nothing.
func (a *Account) Close() {
	if a == nil {
		return
	}
	l := a.l
	l.mu.Lock()
	if a.closed {
		l.mu.Unlock()
		return
	}
	a.closed = true
	if l.accounts[a.id] == a {
		delete(l.accounts, a.id)
	}
	attrs := a.logAttrsLocked()
	l.mu.Unlock()
	l.o.Log.LogAttrs(context.Background(), slog.LevelInfo, "session usage", attrs...)
}

// logAttrsLocked describes the Session's usage for its log line: counts
// only, never text.
func (a *Account) logAttrsLocked() []slog.Attr {
	l := a.l
	attrs := []slog.Attr{slog.String("session", a.id),
		slog.Int64("duration_ms", l.o.Clock.Now().Sub(a.start).Milliseconds())}
	for _, p := range l.providerUsage(a.u) {
		g := []any{
			slog.Uint64("requests", p.GetRequests()), slog.Uint64("retries", p.GetRetries()),
			slog.Uint64("errors", p.GetErrors()), slog.Uint64("cancelled", p.GetCancelledRequests()),
			slog.Uint64("discarded_audio_ms", p.GetDiscardedAudioMs()),
		}
		switch p.GetKind() {
		case soranav1.ProviderKind_PROVIDER_KIND_ASR:
			g = append(g, slog.Uint64("audio_ms", p.GetAudioMs()), slog.Uint64("duplicate_audio_ms", p.GetDuplicateAudioMs()))
		case soranav1.ProviderKind_PROVIDER_KIND_TTS:
			g = append(g, slog.Uint64("characters", p.GetCharacters()), slog.Uint64("duplicate_characters", p.GetDuplicateCharacters()),
				slog.Uint64("synthesized_ms", p.GetSynthesizedMs()))
		}
		if c := p.GetEstimatedCost(); c != nil {
			g = append(g, slog.Float64("estimated_cost", c.GetAmount()), slog.String("currency", c.GetCurrency()))
		}
		attrs = append(attrs, slog.Group(p.GetKind().String()+"."+p.GetProvider(), g...))
	}
	for _, m := range l.agentUsage(a.u) {
		attrs = append(attrs, slog.Group("agent."+m.GetModel(),
			slog.Uint64("input_tokens", m.GetInputTokens()), slog.Uint64("output_tokens", m.GetOutputTokens()),
			slog.Uint64("cache_read_tokens", m.GetCacheReadTokens()), slog.Uint64("cache_write_tokens", m.GetCacheWriteTokens())))
	}
	if d := a.u.drafts; d.offered > 0 {
		attrs = append(attrs, slog.Group("speculation", slog.Uint64("drafts_offered", d.offered),
			slog.Uint64("drafts_confirmed", d.confirmed), slog.Uint64("drafts_discarded", d.discarded)))
	}
	return attrs
}
