// Package clock is the only source of time and timers for Session code
// (ADR 0003). Production uses Real; replay injects a virtual clock from
// internal/testsupport/vclock.
package clock

import "time"

// Clock reads the time and schedules callbacks.
//
// There is deliberately no channel-based timer, ticker or sleep: a goroutine
// woken by a channel receive is invisible to replay's quiescence counter.
// Build tickers by re-arming AfterFunc.
type Clock interface {
	Now() time.Time
	// AfterFunc calls f once d has elapsed. f must not block: it only posts
	// to an inbox. With the real clock, Stop cannot recall an event f has
	// already posted, so timer events carry a token their owner checks.
	AfterFunc(d time.Duration, f func()) Timer
}

// Timer is a pending AfterFunc callback.
type Timer interface {
	// Stop prevents the callback from running. It reports false if the
	// callback already ran or the timer was already stopped.
	Stop() bool
	// Reset schedules the callback to run once d has elapsed from now,
	// whether or not it already ran, as a new AfterFunc would; it reports
	// whether the timer was pending. Re-arming one Timer lets a per-frame
	// ticker run without allocating.
	Reset(d time.Duration) bool
}

// Real returns the wall clock.
func Real() Clock { return realClock{} }

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

func (realClock) AfterFunc(d time.Duration, f func()) Timer { return time.AfterFunc(d, f) }
