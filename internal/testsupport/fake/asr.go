package fake

import (
	"context"
	"errors"
	"strings"
	"time"

	"drkr.io/sorana/audio"
	"drkr.io/sorana/internal/clock"
	"drkr.io/sorana/provider"
)

// ASR is a streaming transcriber with scripted results: the nth Commit
// yields Results[n], with its Segment set, Latency later. Results can carry
// an endpointing hint and a detected language.
//
// With WordEvery set the ASR sends partials: each time a further WordEvery
// of audio has been written to the open segment, a partial Transcript with
// one more word of the next scripted result, Latency later.
type ASR struct {
	Clock     clock.Clock
	Results   []provider.Transcript
	Latency   time.Duration
	WordEvery time.Duration
}

// Partials reports whether the ASR sends partial Transcripts.
func (a *ASR) Partials() bool { return a.WordEvery > 0 }

// Open starts one Session's stream.
func (a *ASR) Open(ctx context.Context, sink func(provider.Transcript)) (provider.TranscribeStream, error) {
	return &asrStream{a: a, ctx: ctx, sink: sink}, nil
}

// asrStream is driven by one listener goroutine; results are delivered
// through the Clock.
type asrStream struct {
	a       *ASR
	ctx     context.Context
	sink    func(provider.Transcript)
	commits int
	samples int
	words   int // words sent as partials in the open segment
}

func (s *asrStream) Write(frame audio.Frame) error {
	s.samples += len(frame)
	if s.a.WordEvery <= 0 || s.commits >= len(s.a.Results) {
		return nil
	}
	all := strings.Fields(s.a.Results[s.commits].Text)
	n := min(len(all), s.samples/int(s.a.WordEvery*audio.InRate/time.Second))
	if n > s.words {
		s.words = n
		r := provider.Transcript{Text: strings.Join(all[:n], " "), Partial: true}
		s.a.Clock.AfterFunc(s.a.Latency, func() {
			if s.ctx.Err() == nil {
				s.sink(r)
			}
		})
	}
	return nil
}

func (s *asrStream) Commit(segment int) error {
	var r provider.Transcript
	switch {
	case s.samples == 0:
		r.Err = errors.New("fake: empty segment")
	case s.commits >= len(s.a.Results):
		r.Err = errors.New("fake: ASR script exhausted")
	default:
		r = s.a.Results[s.commits]
		s.commits++
	}
	r.Segment = segment
	s.samples, s.words = 0, 0
	s.a.Clock.AfterFunc(s.a.Latency, func() {
		if s.ctx.Err() == nil {
			s.sink(r)
		}
	})
	return nil
}

func (s *asrStream) Close() error { return nil }
