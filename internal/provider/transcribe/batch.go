package transcribe

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"drkr.io/sorana/audio"
	"drkr.io/sorana/internal/inbox"
	"drkr.io/sorana/provider"
)

// BatchTranscriber is a batch-only ASR provider, such as an
// OpenAI-compatible transcription endpoint.
type BatchTranscriber interface {
	// Transcribe returns the transcript of one segment of 16 kHz audio.
	Transcribe(ctx context.Context, req BatchRequest) (string, error)
}

// BatchRequest is one segment to transcribe.
type BatchRequest struct {
	PCM []int16
	// Prompt is the stream's earlier transcript text, at most
	// MaxPromptRunes code points ending at a word boundary, for
	// continuity.
	Prompt string
}

// DefaultMaxSegment is the default force cut for batch ASR segments.
const DefaultMaxSegment = 30 * time.Second

// MaxPromptRunes bounds BatchRequest.Prompt.
const MaxPromptRunes = 600

// BatchOptions configures FromBatch.
type BatchOptions struct {
	// MaxSegment force-cuts a segment that runs this long without a pause:
	// the audio so far is transcribed as a piece of its own, so no request
	// covers more than MaxSegment and no audio is sent twice. The pieces'
	// text joins into the segment's Transcript. DefaultMaxSegment when
	// zero.
	MaxSegment time.Duration
	// Counter is the replay in-flight counter; nil in production.
	Counter inbox.Counter
}

// FromBatch wraps b as a provider.Transcriber. The listener commits a segment at
// each inner pause (provider.VAD stop); each segment, or each force-cut piece of
// one, is transcribed once, in order, on one worker goroutine per stream,
// with the stream's earlier text as its prompt. A segment with a failed
// piece reports the error, with the text of the pieces that succeeded.
func FromBatch(b BatchTranscriber, o BatchOptions) provider.Transcriber {
	if o.MaxSegment <= 0 {
		o.MaxSegment = DefaultMaxSegment
	}
	return batchTranscriber{b: b, o: o}
}

type batchTranscriber struct {
	b BatchTranscriber
	o BatchOptions
}

// batchJob is a committed segment, or a force-cut piece of the open one
// when cut is set.
type batchJob struct {
	segment int
	pcm     []int16
	cut     bool
}

func (t batchTranscriber) Open(ctx context.Context, sink func(provider.Transcript)) (provider.TranscribeStream, error) {
	ctx, cancel := context.WithCancel(ctx)
	s := &batchStream{
		jobs:   inbox.New[batchJob](t.o.Counter),
		cancel: cancel,
		max:    int(t.o.MaxSegment * audio.InRate / time.Second),
	}
	s.wg.Go(func() {
		var (
			prompt string
			parts  []string // text of the open segment's pieces
			errs   error    // the open segment's failures
			pieces int      // force-cut pieces of the open segment
			sent   int      // samples of the open segment sent
		)
		s.jobs.Serve(ctx, func(j batchJob) {
			// A segment whose audio all went out in force-cut pieces has
			// nothing left to send.
			if len(j.pcm) > 0 || (!j.cut && pieces == 0) {
				text, err := t.b.Transcribe(ctx, BatchRequest{PCM: j.pcm, Prompt: prompt})
				if ctx.Err() != nil {
					return
				}
				sent += len(j.pcm)
				if err != nil {
					errs = errors.Join(errs, err)
				} else if text = strings.TrimSpace(text); text != "" {
					parts = append(parts, text)
					prompt = tail(prompt+" "+text, MaxPromptRunes)
				}
			}
			if j.cut {
				pieces++
				return
			}
			sink(provider.Transcript{Segment: j.segment, Text: strings.Join(parts, " "), Err: errs,
				Audio: time.Duration(sent) * time.Second / audio.InRate})
			parts, errs, pieces, sent = parts[:0], nil, 0, 0
		})
	})
	return s, nil
}

// tail returns the last n code points of s, starting at a word, without
// surrounding space.
func tail(s string, n int) string {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	cut := len(s)
	for range n {
		_, size := utf8.DecodeLastRuneInString(s[:cut])
		cut -= size
	}
	s = s[cut:]
	if i := strings.IndexByte(s, ' '); i >= 0 {
		s = s[i+1:]
	}
	return strings.TrimSpace(s)
}

type batchStream struct {
	jobs   *inbox.Inbox[batchJob]
	cancel context.CancelFunc
	wg     sync.WaitGroup
	max    int // force-cut length in samples
	pcm    []int16
}

func (s *batchStream) Write(frame audio.Frame) error {
	s.pcm = append(s.pcm, frame...)
	if len(s.pcm) >= s.max {
		s.jobs.Post(inbox.Normal, batchJob{pcm: s.pcm, cut: true})
		s.pcm = nil
	}
	return nil
}

func (s *batchStream) Commit(segment int) error {
	s.jobs.Post(inbox.Normal, batchJob{segment: segment, pcm: s.pcm})
	s.pcm = nil
	return nil
}

func (s *batchStream) Close() error {
	s.cancel()
	s.wg.Wait()
	return nil
}
