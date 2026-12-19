// Package transport declares the media transport a Session runs on.
//
// An embedder supplies a Transport per Session; the engine pulls inbound
// Participant audio from it and publishes the assistant's audio to it.
package transport

import (
	"context"
	"time"

	"drkr.io/sorana/audio"
)

// Transport carries one Session's audio.
type Transport interface {
	// Start begins delivering inbound Participant frames (16 kHz) to
	// onFrame and returns at once. Delivery stops when ctx is done. onFrame
	// never blocks.
	Start(ctx context.Context, onFrame func(audio.Frame)) error
	// Publish sends one outbound frame (48 kHz). It is called from one
	// goroutine and must not block for long.
	Publish(frame audio.Frame) error
}

// RTTReporter is implemented by a Transport that measures its round-trip
// time to the media server. The Heard estimate subtracts half of it from
// published audio; without it the round trip counts as zero.
type RTTReporter interface {
	// RTT returns the latest round-trip time. It is safe for concurrent
	// use.
	RTT() time.Duration
}
