// Package inbox is the two-lane mailbox every Session goroutine serves
// (ADR 0003).
package inbox

import (
	"context"
	"sync"
)

// Lane selects an inbox lane.
type Lane uint8

const (
	// Normal is the FIFO lane.
	Normal Lane = iota
	// Urgent is drained before Normal: hangup, user speech during playback,
	// agent cancel, agent disconnect.
	Urgent
)

// Counter counts in-flight messages for replay quiescence: Add on every
// post, Done once the receiver's handler has returned. A nil Counter, as in
// production, is skipped.
type Counter interface {
	Add()
	Done()
}

// Inbox is a mailbox with strict lane priority: Serve always takes an urgent
// event before a normal one. It is a struct with a one-slot wake channel
// rather than a select over two channels, because select picks randomly
// among ready cases.
//
// Lane priority can reorder one producer's events across lanes, so a
// producer posts at most one event per input to the same inbox, or makes
// its urgent events order-insensitive.
type Inbox[E any] struct {
	mu             sync.Mutex
	urgent, normal queue[E]
	wake           chan struct{}
	counter        Counter
	// closed: no handler will take events any more; they are dropped
	// uncounted.
	closed bool
}

// New returns an empty inbox. counter may be nil.
func New[E any](counter Counter) *Inbox[E] {
	return &Inbox[E]{wake: make(chan struct{}, 1), counter: counter}
}

// Post enqueues e on lane l. It never blocks.
func (in *Inbox[E]) Post(l Lane, e E) {
	in.mu.Lock()
	if in.closed {
		in.mu.Unlock()
		return
	}
	if in.counter != nil {
		in.counter.Add()
	}
	if l == Urgent {
		in.urgent.push(e)
	} else {
		in.normal.push(e)
	}
	in.mu.Unlock()
	select {
	case in.wake <- struct{}{}:
	default:
	}
}

// Serve calls h for each event, urgent lane first, until ctx is done. Only
// one goroutine may serve an inbox. The counter's Done runs after h
// returns, so anything h posted is already counted.
func (in *Inbox[E]) Serve(ctx context.Context, h func(E)) {
	for {
		if e, ok := in.pop(); ok {
			h(e)
			if in.counter != nil {
				in.counter.Done()
			}
			continue
		}
		select {
		case <-in.wake:
		case <-ctx.Done():
			return
		}
	}
}

// Close drops the inbox's queued events and every later one, uncounted, so
// a replay reaches quiescence once the inbox's server has stopped for good.
// Call it after the last Serve returns.
func (in *Inbox[E]) Close() {
	in.mu.Lock()
	in.closed = true
	var n int
	for {
		if _, ok := in.urgent.pop(); !ok {
			break
		}
		n++
	}
	for {
		if _, ok := in.normal.pop(); !ok {
			break
		}
		n++
	}
	in.mu.Unlock()
	if in.counter != nil {
		for range n {
			in.counter.Done()
		}
	}
}

// Cap returns the events the inbox can hold before its lanes grow: its
// memory high-water mark, for bounds tests.
func (in *Inbox[E]) Cap() int {
	in.mu.Lock()
	defer in.mu.Unlock()
	return cap(in.urgent.buf) + cap(in.normal.buf)
}

func (in *Inbox[E]) pop() (E, bool) {
	in.mu.Lock()
	defer in.mu.Unlock()
	if e, ok := in.urgent.pop(); ok {
		return e, true
	}
	return in.normal.pop()
}

// queue is a FIFO that reuses its backing array once drained.
type queue[E any] struct {
	buf  []E
	head int
}

func (q *queue[E]) push(e E) { q.buf = append(q.buf, e) }

func (q *queue[E]) pop() (E, bool) {
	var zero E
	if q.head == len(q.buf) {
		return zero, false
	}
	e := q.buf[q.head]
	q.buf[q.head] = zero
	q.head++
	if q.head == len(q.buf) {
		q.buf, q.head = q.buf[:0], 0
	}
	return e, true
}
