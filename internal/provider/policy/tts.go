package policy

import (
	"context"
	"errors"
	"sync"
	"unicode/utf8"

	"drkr.io/sorana/expression"
	"drkr.io/sorana/internal/clock"
	"drkr.io/sorana/internal/provider/perr"
	"drkr.io/sorana/provider"
)

// TTSEntry is one TTS provider in a failover list.
type TTSEntry struct {
	Entry
	Synth provider.Synthesizer
}

// TTSOptions configures NewTTS.
type TTSOptions struct {
	// Entries is the failover list: the primary first, then the
	// alternatives in order. Paid alternatives are never picked.
	Entries []TTSEntry
	Monitor *Monitor
	Clock   clock.Clock
	// Meter is the usage and budget hook; nil records nothing.
	Meter Meter
}

// TTS is a TTS failover list under the reliability policy. It is a
// provider.SynthesizerFactory.
type TTS struct {
	o TTSOptions
}

// NewTTS returns the policy for o's providers.
func NewTTS(o TTSOptions) (*TTS, error) {
	if len(o.Entries) == 0 || o.Monitor == nil || o.Clock == nil {
		return nil, errors.New("policy: TTS needs entries, a monitor and a clock")
	}
	return &TTS{o: o}, nil
}

// Open starts a synthesis outside any Session on the provider picked now.
func (t *TTS) Open(ctx context.Context, sink func(provider.Synthesis)) (provider.SynthesisStream, error) {
	return t.ForSession("").Open(ctx, sink)
}

// ForSession picks the Session's provider, which serves every Response of
// the Session.
func (t *TTS) ForSession(id string) provider.Synthesizer {
	entries := make([]Entry, len(t.o.Entries))
	for i, e := range t.o.Entries {
		entries[i] = e.Entry
	}
	return &ttsPolicy{t: t, e: t.o.Entries[pick(t.o.Monitor, perr.TTS, entries)], session: id}
}

// ttsPolicy is one Session's pinned TTS provider.
type ttsPolicy struct {
	t       *TTS
	e       TTSEntry
	session string
}

func (p *ttsPolicy) record(e Event) {
	if m := p.t.o.Meter; m != nil {
		e.Kind, e.Provider = perr.TTS, p.e.Name
		m.Record(p.session, e)
	}
}

// Open starts one Response's synthesis. A connection error or 5xx opening
// it is retried once.
func (p *ttsPolicy) Open(ctx context.Context, sink func(provider.Synthesis)) (provider.SynthesisStream, error) {
	o, name := p.t.o, p.e.Name
	if o.Monitor.Exhausted(perr.TTS, name) || (o.Meter != nil && o.Meter.Spent(p.session, perr.TTS, name)) {
		return nil, exhausted(perr.TTS, name)
	}
	s := &ttsStream{p: p, ctx: ctx, sink: sink, lastAudio: -1, retried: -1}
	for retry := false; ; retry = true {
		att := s.attempt
		ictx, cancel := context.WithCancel(ctx)
		inner, err := p.e.Synth.Open(ictx, func(syn provider.Synthesis) { s.deliver(att, 0, syn) })
		if err == nil {
			s.inner, s.innerAtt, s.cancel = inner, att, cancel
			return s, nil
		}
		cancel()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		err = stamp(err, perr.TTS, name)
		p.record(Event{Retry: retry, Err: err})
		if perr.Exhausting(err) {
			o.Monitor.Exhaust(perr.TTS, name)
		}
		if retry || !perr.IsClass(err, perr.Transient) {
			return nil, err
		}
		s.mu.Lock()
		s.attempt++
		s.mu.Unlock()
	}
}

// errClosed is returned by a Write after Close.
var errClosed = errors.New("policy: tts write after close")

// errEnded is returned by a Write after the stream delivered its failure.
var errEnded = errors.New("policy: tts synthesis ended")

type ttsWrite struct {
	text  string
	exprs []expression.Placement
}

// ttsStream is one Response's synthesis. The writer (Write and Close, and
// a retry rewriting the text) holds wmu while it calls the inner stream;
// inner sinks take only mu, so an inner stream may deliver from inside its
// Write or Close.
type ttsStream struct {
	p    *ttsPolicy
	ctx  context.Context
	sink func(provider.Synthesis)

	wmu    sync.Mutex
	writes []ttsWrite
	closed bool
	// inner serves attempt innerAtt.
	inner    provider.SynthesisStream
	innerAtt int

	mu sync.Mutex
	// attempt numbers the inner streams; deliveries from older ones are
	// dropped.
	attempt int
	cancel  context.CancelFunc
	// ended: the Final chunk or failure was delivered.
	ended bool
	// lastAudio is the latest segment with audio; retried the segment
	// last retried.
	lastAudio, retried int
	audio              bool
	timer              clock.Timer
}

// Write sends text to the current inner stream, or keeps it for the
// retry being opened.
func (s *ttsStream) Write(t string, exprs []expression.Placement) (int, error) {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	if s.closed {
		return 0, errClosed
	}
	if err := s.ctx.Err(); err != nil {
		return 0, err
	}
	s.mu.Lock()
	ended, att := s.ended, s.attempt
	if s.timer == nil {
		s.timer = s.p.t.o.Clock.AfterFunc(FirstAudio, s.firstAudioMissed)
	}
	s.mu.Unlock()
	if ended {
		return 0, errEnded
	}
	s.writes = append(s.writes, ttsWrite{text: t, exprs: exprs})
	if s.innerAtt != att {
		return 0, nil // a retry is opening; it writes this too
	}
	dropped, err := s.inner.Write(t, exprs)
	if err != nil {
		return dropped, s.writeFailed(att, len(s.writes)-1, err)
	}
	s.p.record(Event{Chars: utf8.RuneCountInString(t)})
	return dropped, nil
}

// Close marks the text complete.
func (s *ttsStream) Close() error {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	s.mu.Lock()
	att := s.attempt
	s.mu.Unlock()
	if s.innerAtt != att {
		return nil // the retry closes its stream once rewritten
	}
	if err := s.inner.Close(); err != nil {
		return s.writeFailed(att, max(len(s.writes)-1, 0), err)
	}
	return nil
}

// writeFailed handles an inner Write or Close error for writes[seg]. A
// provider error is a failure of the stream; any other error means the
// inner stream already failed and is delivering that failure.
func (s *ttsStream) writeFailed(att, seg int, err error) error {
	if s.ctx.Err() != nil {
		return s.ctx.Err()
	}
	var pe *perr.Error
	if errors.As(err, &pe) {
		s.mu.Lock()
		s.failure(att, seg, err)
		s.mu.Unlock()
	}
	return nil
}

// deliver takes a chunk from inner stream att, whose Segment 0 is
// writes[base].
func (s *ttsStream) deliver(att, base int, syn provider.Synthesis) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if att != s.attempt || s.ended || s.ctx.Err() != nil {
		return
	}
	syn.Segment += base
	if syn.Err != nil {
		s.failure(att, syn.Segment, syn.Err)
		return
	}
	if len(syn.PCM) > 0 {
		s.lastAudio = max(s.lastAudio, syn.Segment)
		s.audio = true
	}
	if syn.Final {
		s.end()
	} else if s.audio && s.timer != nil {
		s.timer.Stop()
	}
	s.sink(syn)
}

// failure handles a failure of segment seg on inner stream att: it is
// retried once when it is a connection error or 5xx, the segment has no
// audio yet and the first-audio deadline has not passed; otherwise the
// stream fails. Called with mu held.
func (s *ttsStream) failure(att, seg int, err error) {
	if att != s.attempt || s.ended {
		return
	}
	name := s.p.e.Name
	err = stamp(err, perr.TTS, name)
	s.p.record(Event{Err: err})
	if perr.Exhausting(err) {
		s.p.t.o.Monitor.Exhaust(perr.TTS, name)
	}
	if perr.IsClass(err, perr.Transient) && seg > s.lastAudio && seg > s.retried {
		s.retried = seg
		s.attempt++
		s.cancel()
		go s.reopen(s.attempt, seg)
		return
	}
	s.fail(seg, err)
}

// fail delivers err as the stream's Final chunk. Called with mu held.
func (s *ttsStream) fail(seg int, err error) {
	s.end()
	s.cancel()
	s.sink(provider.Synthesis{Final: true, Err: err, Segment: seg})
}

// end marks the stream delivered. Called with mu held.
func (s *ttsStream) end() {
	s.ended = true
	if s.timer != nil {
		s.timer.Stop()
	}
}

// reopen is the retry: it opens attempt att and rewrites the text from
// writes[k], recording it as duplicates.
func (s *ttsStream) reopen(att, k int) {
	ictx, cancel := context.WithCancel(s.ctx)
	inner, err := s.p.e.Synth.Open(ictx, func(syn provider.Synthesis) { s.deliver(att, k, syn) })
	s.mu.Lock()
	if att != s.attempt || s.ended || s.ctx.Err() != nil {
		s.mu.Unlock()
		cancel()
		return
	}
	s.cancel = cancel
	if err != nil {
		s.failure(att, k, err)
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()

	s.wmu.Lock()
	defer s.wmu.Unlock()
	s.inner, s.innerAtt = inner, att
	chars := 0
	for i := k; i < len(s.writes); i++ {
		w := s.writes[i]
		if _, err := inner.Write(w.text, w.exprs); err != nil {
			_ = s.writeFailed(att, i, err)
			return
		}
		chars += utf8.RuneCountInString(w.text)
	}
	s.p.record(Event{Chars: chars, Retry: true})
	if s.closed {
		if err := inner.Close(); err != nil {
			_ = s.writeFailed(att, max(len(s.writes)-1, k), err)
		}
	}
}

// firstAudioMissed fails the stream when no audio arrived within
// FirstAudio of its first text.
func (s *ttsStream) firstAudioMissed() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.audio || s.ended || s.ctx.Err() != nil {
		return
	}
	err := &perr.Error{Kind: perr.TTS, Provider: s.p.e.Name, Class: perr.Timeout}
	s.p.record(Event{Err: err})
	s.fail(max(s.lastAudio, 0), err)
}
