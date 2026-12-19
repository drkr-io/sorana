// Package fake holds deterministic fakes for replay: a PCM-fixture
// transport and scripted providers. Fakes deliver results through the
// Clock, so each result is its own replay step.
package fake

import (
	"context"
	"sync"
	"time"

	"drkr.io/sorana/audio"
	"drkr.io/sorana/internal/clock"
)

// Transport plays an inbound PCM fixture in real-time-paced 20 ms frames
// and captures every published frame. It is a calltransport.Connected whose
// call is lost only when Lose says so.
type Transport struct {
	clk clock.Clock
	in  []int16

	mu        sync.Mutex
	published []Published
	rtt       time.Duration

	stop sync.Once
	done chan struct{}
	err  error
}

// Lose makes the Transport lose the call on its own with err, as a
// connection to a media server would.
func (t *Transport) Lose(err error) {
	t.stop.Do(func() {
		t.err = err
		close(t.done)
	})
}

// Done is closed once the Transport was closed or lost the call.
func (t *Transport) Done() <-chan struct{} { return t.done }

// Err is why the Transport lost the call; nil if it was closed. Call it
// once Done is closed.
func (t *Transport) Err() error { return t.err }

// Close stops the Transport.
func (t *Transport) Close() error {
	t.Lose(nil)
	return nil
}

// SetRTT sets the round-trip time the Transport reports: scripted network
// stats.
func (t *Transport) SetRTT(d time.Duration) {
	t.mu.Lock()
	t.rtt = d
	t.mu.Unlock()
}

// RTT returns the round-trip time last set.
func (t *Transport) RTT() time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.rtt
}

// Published is one captured outbound frame.
type Published struct {
	At    time.Time
	Frame audio.Frame
}

// NewTransport returns a Transport that plays in (16 kHz) from the moment
// Start is called. A partial last frame is dropped.
func NewTransport(clk clock.Clock, in []int16) *Transport {
	return &Transport{clk: clk, in: in, done: make(chan struct{})}
}

// Start schedules the fixture's frames, the first one 20 ms from now.
func (t *Transport) Start(ctx context.Context, onFrame func(audio.Frame)) error {
	var next func(int)
	next = func(i int) {
		if (i+1)*audio.InFrameSamples > len(t.in) {
			return
		}
		t.clk.AfterFunc(audio.FrameDuration, func() {
			if ctx.Err() != nil {
				return
			}
			f := t.in[i*audio.InFrameSamples : (i+1)*audio.InFrameSamples : (i+1)*audio.InFrameSamples]
			onFrame(f)
			next(i + 1)
		})
	}
	next(0)
	return nil
}

// Publish captures frame.
func (t *Transport) Publish(frame audio.Frame) error {
	f := make(audio.Frame, len(frame))
	copy(f, frame)
	t.mu.Lock()
	t.published = append(t.published, Published{At: t.clk.Now(), Frame: f})
	t.mu.Unlock()
	return nil
}

// Published returns the frames published so far.
func (t *Transport) Published() []Published {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]Published(nil), t.published...)
}
