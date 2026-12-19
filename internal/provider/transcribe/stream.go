// Package transcribe holds the engine's internal ASR building blocks: the
// batch and streaming-connection shapes that the reliability policy wraps
// as provider.Transcriber.
package transcribe

import "context"

// StreamDialer is a streaming ASR wire protocol, such as the OpenAI
// Realtime transcription WebSocket. The reliability policy wraps it as a
// provider.Transcriber: it opens a connection on speech, closes it once idle, and
// maps commits to segments.
type StreamDialer interface {
	// Dial opens one connection; it returns once the connection is ready
	// for audio. sink receives the connection's results, never two at
	// once, until a result with Closed set, the last.
	Dial(ctx context.Context, sink func(StreamResult)) (StreamConn, error)
	// Partials reports whether connections send partial results.
	Partials() bool
}

// StreamConn is one open connection. Its methods are called from one
// goroutine.
type StreamConn interface {
	// Append sends audio.InRate audio to the open segment.
	Append(pcm []int16) error
	// Commit ends the open segment. Its final result carries the
	// commit's 0-based index on this connection.
	Commit() error
	// Close closes the connection; sink then receives Closed with no
	// error. Commits without a final result get none.
	Close() error
}

// StreamResult is one result on a connection.
type StreamResult struct {
	// Commit is the index of the commit a final result answers.
	Commit int
	// Text is the commit's transcript, or with Partial set the open
	// segment's transcript so far.
	Text string
	// Partial marks an interim result for the open segment.
	Partial bool
	// Language is the BCP 47 language the provider detected, if any.
	Language string
	// Err reports a failed commit, or with Closed why the connection
	// ended: nil when Close ended it.
	Err error
	// Closed reports the connection ended: the last result.
	Closed bool
}
