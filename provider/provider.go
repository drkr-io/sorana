// Package provider declares the provider interfaces an embedder implements
// to run the engine on its own voice activity detection, turn detection,
// speech recognition and speech synthesis.
//
// Frame-synchronous providers (VAD, turn detection) run inline on the
// listener goroutine. ASR and TTS are streaming-session shaped: results
// reach the engine through a sink the engine passes to Open. A sink never
// blocks (it posts to an inbox), and a provider calls it from at most one
// goroutine at a time.
//
// Audio is mono int16 PCM in the frame types of package audio: inbound
// audio at audio.InRate, synthesised audio at audio.OutRate.
package provider

import (
	"context"
	"time"

	"drkr.io/sorana/audio"
	"drkr.io/sorana/expression"
)

// VAD scores voice activity per inbound frame.
type VAD interface {
	// Speech returns the probability that frame contains speech.
	Speech(frame audio.Frame) float32
}

// VADFactory is a VAD with per-stream state. Each Session scores its
// audio on its own VAD from NewVAD.
type VADFactory interface {
	VAD
	// NewVAD returns a VAD with fresh state for one Session.
	NewVAD() VAD
}

// TurnDetector scores whether the user has finished their Turn.
type TurnDetector interface {
	// EndOfTurn returns the probability that the Turn whose audio is pcm
	// (16 kHz, at most the last 8 s) is complete.
	EndOfTurn(pcm []int16) (float32, error)
}

// Transcriber is a streaming ASR provider.
type Transcriber interface {
	// Open starts a transcription stream for one Session. sink receives
	// the stream's results until ctx is done or the stream is closed.
	Open(ctx context.Context, sink func(Transcript)) (TranscribeStream, error)
}

// TranscriberFactory is a Transcriber that picks a provider per Session,
// such as a failover list. The engine calls ForSession once at Session
// start and the Session keeps the Transcriber it returns.
type TranscriberFactory interface {
	Transcriber
	// ForSession returns the Transcriber for the Session with this ID.
	ForSession(id string) Transcriber
}

// TranscribeStream takes inbound audio and segment boundaries.
type TranscribeStream interface {
	// Write appends one inbound frame to the current segment.
	Write(frame audio.Frame) error
	// Commit ends the current segment and requests its final transcript,
	// delivered as a Transcript with the same segment number.
	Commit(segment int) error
	// Close ends the stream and waits for its goroutines.
	Close() error
}

// Transcript is one ASR result.
type Transcript struct {
	// Segment is the number passed to Commit.
	Segment int
	// Text is the segment's transcript. With Err set it holds only what
	// was transcribed, usually nothing.
	Text string
	// Err reports a failed segment, or a failed part of one.
	Err error
	// Endpoint is the provider's endpointing hint: the Turn ended with
	// this segment. It can only bring a commit forward, never before the
	// segment's VAD stop.
	Endpoint bool
	// Language is the BCP 47 language the provider detected; empty when
	// it does not detect languages.
	Language string
	// Partial marks an interim result for the segment still open, before
	// its Commit: Text is the segment's transcript so far and Segment is
	// unset. Only a PartialTranscriber's streams send partials.
	Partial bool
	// Audio is how much of the segment's audio was sent for
	// transcription, for usage accounting; zero on partials.
	Audio time.Duration
}

// PartialTranscriber is a streaming Transcriber whose streams send partial
// Transcripts while a segment is open. Speech during playback is streamed
// only to such a provider, for the word-count barge-in rule; with any
// other Transcriber it is held back, so a user backchannel is never
// transcribed.
type PartialTranscriber interface {
	Transcriber
	// Partials reports whether the provider sends partial Transcripts.
	Partials() bool
}

// Synthesizer is a streaming TTS provider.
type Synthesizer interface {
	// Open starts synthesis of one Response's text. sink receives audio
	// until a Synthesis with Final set, or until ctx is done.
	Open(ctx context.Context, sink func(Synthesis)) (SynthesisStream, error)
}

// SynthesizerFactory is a Synthesizer that picks a provider per Session,
// such as a failover list. The engine calls ForSession once at Session
// start and every Response of the Session uses the Synthesizer it returns.
type SynthesizerFactory interface {
	Synthesizer
	// ForSession returns the Synthesizer for the Session with this ID.
	ForSession(id string) Synthesizer
}

// SynthesisStream takes a Response's text.
type SynthesisStream interface {
	// Write appends text to synthesise, with the Expressions placed in
	// it (nil for none). Text is plain: the stream escapes or strips any
	// provider syntax in it and speaks it verbatim. Expressions the
	// voice does not support are dropped; dropped counts them.
	Write(text string, exprs []expression.Placement) (dropped int, err error)
	// Close marks the text complete; synthesis of what was written
	// continues.
	Close() error
}

// Synthesis is one chunk of synthesised audio.
type Synthesis struct {
	// PCM is mono int16 at audio.OutRate. It is owned by the receiver.
	PCM []int16
	// Final marks the last chunk of the Response.
	Final bool
	// Err reports failed synthesis; it is always Final.
	Err error
	// Segment is the 0-based index of the Write call whose text this
	// audio speaks. Chunks arrive in Write order: a chunk with a higher
	// Segment, or a Final one, completes the earlier Segments' audio.
	Segment int
	// Words optionally carries word timestamps for this chunk's audio, in
	// order; nil when the provider has none.
	Words []WordMark
}

// WordMark is a word timestamp within one Segment's audio.
type WordMark struct {
	// End is the code-point offset in the Segment's text where the word
	// ends.
	End int
	// Sample is where the word's audio ends, in samples from the
	// Segment's first sample.
	Sample int
}

// PreRollStream is a TranscribeStream that takes pre-roll: the audio just
// before each speech onset, so the provider hears the onset whole. The
// engine writes it with WritePreRoll ahead of the onset's first Write.
type PreRollStream interface {
	TranscribeStream
	// PreRoll returns how much audio before an onset the stream takes.
	PreRoll() time.Duration
	// WritePreRoll appends pre-roll to the segment about to start. dup of
	// its samples were written to the stream before, as the end of an
	// earlier segment: they are sent twice and recorded as duplicates.
	WritePreRoll(pcm []int16, dup int) error
}
