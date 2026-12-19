// Package vclock is the replay clock: virtual time that advances only when
// every Session goroutine is quiescent (ADR 0003).
//
// A Session goroutine may wake only through a tracked inbox or a clock
// callback. Every inbox post is counted by a Tracker and released after the
// handler returns, so a zero count means every goroutine is parked on an
// empty inbox. The driver then fires the earliest timer, ties broken by
// creation order, and waits for quiescence again.
package vclock

import (
	"container/heap"
	"context"
	"fmt"
	"sync"
	"time"

	"drkr.io/sorana/internal/clock"
)

// Tracker counts in-flight messages. It implements inbox.Counter.
type Tracker struct {
	mu   sync.Mutex
	n    int
	idle chan struct{} // closed while n == 0
}

// NewTracker returns an idle Tracker.
func NewTracker() *Tracker {
	idle := make(chan struct{})
	close(idle)
	return &Tracker{idle: idle}
}

// Add counts one message.
func (t *Tracker) Add() {
	t.mu.Lock()
	if t.n == 0 {
		t.idle = make(chan struct{})
	}
	t.n++
	t.mu.Unlock()
}

// Done releases one message.
func (t *Tracker) Done() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.n--
	switch {
	case t.n < 0:
		panic("vclock: Tracker.Done without Add")
	case t.n == 0:
		close(t.idle)
	}
}

// WaitIdle waits until no message is in flight, or fails after the
// wall-clock timeout: a missed Done or an untracked wake-up hangs replay.
func (t *Tracker) WaitIdle(timeout time.Duration) error {
	t.mu.Lock()
	idle := t.idle
	t.mu.Unlock()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-idle:
		return nil
	case <-timer.C:
		t.mu.Lock()
		n := t.n
		t.mu.Unlock()
		return fmt.Errorf("vclock: not quiescent after %v: %d messages in flight", timeout, n)
	}
}

// Clock is a virtual clock. Its callbacks run on the driver goroutine, one
// at a time.
type Clock struct {
	tr *Tracker
	// Watchdog bounds each wait for quiescence, in wall-clock time.
	Watchdog time.Duration

	mu    sync.Mutex
	now   time.Time
	seq   uint64
	queue timerHeap
	steps int
}

var _ clock.Clock = (*Clock)(nil)

// Epoch is the virtual time every replay starts at.
var Epoch = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// New returns a Clock at Epoch whose driver waits on tr.
func New(tr *Tracker) *Clock {
	return &Clock{tr: tr, Watchdog: 10 * time.Second, now: Epoch}
}

// Now returns the virtual time.
func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// AfterFunc schedules f at Now()+d. Timers due at the same instant fire in
// creation order.
func (c *Clock) AfterFunc(d time.Duration, f func()) clock.Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seq++
	t := &timer{c: c, when: c.now.Add(max(d, 0)), seq: c.seq, f: f}
	heap.Push(&c.queue, t)
	return t
}

// Steps returns the number of timers fired so far.
func (c *Clock) Steps() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.steps
}

// RunFor advances virtual time by d. It repeatedly waits for quiescence and
// fires the earliest timer due by then, and returns once the system is
// quiescent with no timer due.
func (c *Clock) RunFor(d time.Duration) error {
	c.mu.Lock()
	end := c.now.Add(d)
	c.mu.Unlock()
	for {
		if err := c.tr.WaitIdle(c.Watchdog); err != nil {
			return err
		}
		c.mu.Lock()
		if len(c.queue) == 0 || c.queue[0].when.After(end) {
			c.now = end
			c.mu.Unlock()
			return nil
		}
		t := heap.Pop(&c.queue).(*timer)
		c.now = t.when
		c.steps++
		c.mu.Unlock()
		t.f()
	}
}

// Sleep blocks the calling goroutine for d of virtual time, or until ctx is
// done. It models a blocking provider call. The caller must hold one
// in-flight count (it runs inside a tracked handler): Sleep releases it
// while blocked and holds it again on return.
func (c *Clock) Sleep(ctx context.Context, d time.Duration) error {
	wake := make(chan struct{})
	t := c.AfterFunc(d, func() {
		c.tr.Add()
		close(wake)
	})
	c.tr.Done()
	select {
	case <-wake:
		return nil
	case <-ctx.Done():
		if t.Stop() {
			c.tr.Add()
		} else {
			<-wake
		}
		return ctx.Err()
	}
}

type timer struct {
	c     *Clock
	when  time.Time
	seq   uint64
	f     func()
	index int // in the heap; -1 once fired or stopped
}

func (t *timer) Stop() bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	if t.index < 0 {
		return false
	}
	heap.Remove(&t.c.queue, t.index)
	return true
}

// Reset reschedules the timer at Now()+d. It takes the next creation
// order, exactly as a new AfterFunc would, so replays are unchanged.
func (t *timer) Reset(d time.Duration) bool {
	c := t.c
	c.mu.Lock()
	defer c.mu.Unlock()
	pending := t.index >= 0
	if pending {
		heap.Remove(&c.queue, t.index)
	}
	c.seq++
	t.when, t.seq = c.now.Add(max(d, 0)), c.seq
	heap.Push(&c.queue, t)
	return pending
}

type timerHeap []*timer

func (h timerHeap) Len() int { return len(h) }

func (h timerHeap) Less(i, j int) bool {
	if !h[i].when.Equal(h[j].when) {
		return h[i].when.Before(h[j].when)
	}
	return h[i].seq < h[j].seq
}

func (h timerHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].index, h[j].index = i, j
}

func (h *timerHeap) Push(x any) {
	t := x.(*timer)
	t.index = len(*h)
	*h = append(*h, t)
}

func (h *timerHeap) Pop() any {
	old := *h
	t := old[len(old)-1]
	old[len(old)-1] = nil
	t.index = -1
	*h = old[:len(old)-1]
	return t
}
