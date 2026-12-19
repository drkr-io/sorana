// Package policy applies Sorana's provider reliability policy around the
// ASR and TTS adapters: per-request deadlines, at most one retry and only
// after a connection error or 5xx, cooldown of exhausted providers with
// health events, opt-in failover applied only at Session start and never
// to a paid provider, per-Session pinning, and a per-Session budget hook.
//
// A policy set is shared by every Session. The engine calls ForSession at
// Session start; the provider picked then serves the Session to its end,
// so the capabilities announced in session.started stay true.
package policy

import (
	"errors"
	"sync"
	"time"

	"drkr.io/sorana/internal/clock"
	"drkr.io/sorana/internal/provider/perr"
)

// Timeouts and the default cooldown.
const (
	// BatchBase and BatchPerAudio make a batch ASR request's deadline:
	// BatchBase plus BatchPerAudio times the segment's duration. A retry
	// shares the deadline.
	BatchBase     = 5 * time.Second
	BatchPerAudio = 0.5
	// FirstAudio bounds the wait for a Response's first audio, from its
	// first text written to the TTS. A retry shares the deadline.
	FirstAudio = 3 * time.Second
	// Connect bounds opening a streaming provider's connection.
	Connect = 3 * time.Second
	// DefaultCooldown is how long an exhausted provider is skipped.
	DefaultCooldown = time.Minute
)

// BatchDeadline returns the deadline of a batch ASR request for audio
// lasting d.
func BatchDeadline(d time.Duration) time.Duration {
	return BatchBase + time.Duration(BatchPerAudio*float64(d))
}

// Health reports a provider becoming exhausted or recovering. It belongs
// to no Session.
type Health struct {
	Kind     perr.Kind
	Provider string
	// Exhausted is set while the provider cools down for Cooldown; unset
	// once the cooldown has ended.
	Exhausted bool
	Cooldown  time.Duration
}

// Event is one provider request, for usage records.
type Event struct {
	Kind     perr.Kind
	Provider string
	// Audio is the audio sent (ASR); Chars the code points sent (TTS).
	Audio time.Duration
	Chars int
	// Retry marks the one retry of a request: its audio or characters are
	// duplicates.
	Retry bool
	// Duplicate is the part of Audio sent before, outside a retry:
	// streaming pre-roll that overlaps audio already streamed.
	Duplicate time.Duration
	// Err is the request's failure; nil when it succeeded.
	Err error
}

// Meter is the per-Session usage and budget hook. Its methods are called
// from provider goroutines and must not block.
type Meter interface {
	// Record reports one request of the Session.
	Record(session string, e Event)
	// Spent reports whether the Session's budget for the provider is
	// spent. It is checked before every request, so the segment in flight
	// finishes; afterwards the provider counts as exhausted for the
	// Session, without a cooldown or health event.
	Spent(session string, kind perr.Kind, provider string) bool
}

// Monitor tracks which providers are exhausted, daemon-wide, and reports
// changes. It is safe for concurrent use.
type Monitor struct {
	clk      clock.Clock
	cooldown time.Duration
	health   func(Health)

	mu        sync.Mutex
	exhausted map[key]clock.Timer
}

type key struct {
	kind perr.Kind
	name string
}

// NewMonitor returns a Monitor whose exhausted providers cool down for
// cooldown (DefaultCooldown when zero). health, if set, receives every
// change, outside the Monitor's lock; it must not block.
func NewMonitor(clk clock.Clock, cooldown time.Duration, health func(Health)) *Monitor {
	if cooldown <= 0 {
		cooldown = DefaultCooldown
	}
	return &Monitor{clk: clk, cooldown: cooldown, health: health, exhausted: map[key]clock.Timer{}}
}

// Exhaust marks a provider exhausted for the cooldown. A provider already
// exhausted keeps its cooldown.
func (m *Monitor) Exhaust(kind perr.Kind, name string) {
	k := key{kind, name}
	m.mu.Lock()
	if _, ok := m.exhausted[k]; ok {
		m.mu.Unlock()
		return
	}
	var t clock.Timer
	t = m.clk.AfterFunc(m.cooldown, func() {
		m.mu.Lock()
		if m.exhausted[k] != t {
			m.mu.Unlock()
			return
		}
		delete(m.exhausted, k)
		m.mu.Unlock()
		m.report(Health{Kind: kind, Provider: name})
	})
	m.exhausted[k] = t
	m.mu.Unlock()
	m.report(Health{Kind: kind, Provider: name, Exhausted: true, Cooldown: m.cooldown})
}

func (m *Monitor) report(h Health) {
	if m.health != nil {
		m.health(h)
	}
}

// Exhausted reports whether a provider is cooling down.
func (m *Monitor) Exhausted(kind perr.Kind, name string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.exhausted[key{kind, name}]
	return ok
}

// Entry is one provider in a failover list.
type Entry struct {
	// Name identifies the provider in errors, health and usage.
	Name string
	// Paid marks a provider billed per use: never a failover target.
	Paid bool
}

// pick returns the index of the entry a new Session uses: the first not
// exhausted, where only the primary (index 0) may be paid. With none
// available it is the primary, whose requests then fail as exhausted.
func pick(m *Monitor, kind perr.Kind, entries []Entry) int {
	for i, e := range entries {
		if i > 0 && e.Paid {
			continue
		}
		if !m.Exhausted(kind, e.Name) {
			return i
		}
	}
	return 0
}

// exhausted returns the error for a request not sent because the
// provider is cooling down or the Session's budget is spent.
func exhausted(kind perr.Kind, name string) *perr.Error {
	return &perr.Error{Kind: kind, Provider: name, Class: perr.Exhausted}
}

// stamp names the configured provider in err's *perr.Error, which carries
// the adapter's name, returning err unchanged otherwise.
func stamp(err error, kind perr.Kind, name string) error {
	var pe *perr.Error
	if !errors.As(err, &pe) {
		return err
	}
	c := *pe
	c.Kind, c.Provider = kind, name
	return &c
}
