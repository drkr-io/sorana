package fake

import (
	"context"
	"errors"
	"math"
	"slices"
	"time"
	"unicode/utf8"

	"drkr.io/sorana/audio"
	"drkr.io/sorana/expression"
	"drkr.io/sorana/internal/clock"
	"drkr.io/sorana/internal/provider/transcribe"
	"drkr.io/sorana/provider"
)

// VAD treats a frame as speech when its mean absolute amplitude reaches
// Threshold.
type VAD struct {
	Threshold int
}

// Speech returns 1 for a loud frame and 0 otherwise.
func (v VAD) Speech(frame audio.Frame) float32 {
	if len(frame) == 0 {
		return 0
	}
	var sum int
	for _, s := range frame {
		sum += max(int(s), -int(s))
	}
	if sum/len(frame) >= v.Threshold {
		return 1
	}
	return 0
}

// TurnDetector returns scripted end-of-turn scores in call order. It is
// called from one listener goroutine.
type TurnDetector struct {
	Scores []float32
	calls  int
}

// EndOfTurn returns the next scripted score.
func (d *TurnDetector) EndOfTurn([]int16) (float32, error) {
	if d.calls >= len(d.Scores) {
		return 0, errors.New("fake: turn detector script exhausted")
	}
	d.calls++
	return d.Scores[d.calls-1], nil
}

// BatchASR returns scripted transcripts in call order, each after Latency
// of virtual time. Sleep models the blocking request; pass
// (*vclock.Clock).Sleep.
type BatchASR struct {
	Texts []string
	// Errs fails the nth request with Errs[n] when that is not nil; its
	// Texts entry is unused.
	Errs    []error
	Latency time.Duration
	Sleep   func(context.Context, time.Duration) error
	calls   int
}

// Transcribe returns the next scripted transcript. The engine's batch
// wrapper calls it sequentially.
func (a *BatchASR) Transcribe(ctx context.Context, req transcribe.BatchRequest) (string, error) {
	if err := a.Sleep(ctx, a.Latency); err != nil {
		return "", err
	}
	if len(req.PCM) == 0 {
		return "", errors.New("fake: empty segment")
	}
	n := a.calls
	if n < len(a.Errs) && a.Errs[n] != nil {
		a.calls++
		return "", a.Errs[n]
	}
	if n >= len(a.Texts) {
		return "", errors.New("fake: ASR script exhausted")
	}
	a.calls++
	return a.Texts[n], nil
}

// TTS synthesises FramesPerRune 20 ms frames of a tone per code point once
// the text is complete. The first chunk arrives FirstAudio after Close,
// then one chunk of up to ChunkFrames frames every ChunkEvery. A chunk
// never spans two Writes, and carries the index of the Write it speaks.
type TTS struct {
	Clock         clock.Clock
	FramesPerRune int
	ChunkFrames   int
	FirstAudio    time.Duration
	ChunkEvery    time.Duration
	// Words adds a word timestamp at the end of each word.
	Words bool
	// IgnoreCancel keeps delivering audio after the synthesis is
	// cancelled, like a provider whose late chunks are already in flight.
	IgnoreCancel bool
	// Expressions lists the Expression kinds the voice supports; it drops
	// the others. Nil supports every kind.
	Expressions []expression.Kind
}

// Open starts one Response's synthesis.
func (t *TTS) Open(ctx context.Context, sink func(provider.Synthesis)) (provider.SynthesisStream, error) {
	return &ttsStream{t: t, ctx: ctx, sink: sink}, nil
}

type ttsStream struct {
	t     *TTS
	ctx   context.Context
	sink  func(provider.Synthesis)
	runes int
	segs  []string // text of each Write
}

// Write records text. Supported Expressions are accepted but render no
// audio; the others are dropped.
func (s *ttsStream) Write(t string, exprs []expression.Placement) (int, error) {
	s.runes += utf8.RuneCountInString(t)
	s.segs = append(s.segs, t)
	dropped := 0
	if s.t.Expressions != nil {
		for _, e := range exprs {
			if !slices.Contains(s.t.Expressions, e.Kind) {
				dropped++
			}
		}
	}
	return dropped, nil
}

func (s *ttsStream) Close() error {
	perRune := s.t.FramesPerRune * audio.OutFrameSamples
	pcm := tone(s.runes*perRune, 220, audio.OutRate)
	var chunks []provider.Synthesis
	for i, seg := range s.segs {
		n := utf8.RuneCountInString(seg) * perRune
		var words []provider.WordMark
		if s.t.Words {
			words = wordMarks(seg, perRune)
		}
		for off := 0; off < n; {
			k := min(s.t.ChunkFrames*audio.OutFrameSamples, n-off)
			c := provider.Synthesis{PCM: pcm[:k:k], Segment: i}
			for len(words) > 0 && words[0].Sample <= off+k {
				c.Words = append(c.Words, words[0])
				words = words[1:]
			}
			chunks = append(chunks, c)
			pcm = pcm[k:]
			off += k
		}
	}
	if len(chunks) == 0 {
		chunks = append(chunks, provider.Synthesis{})
	}
	chunks[len(chunks)-1].Final = true
	var deliver func(rest []provider.Synthesis, d time.Duration)
	deliver = func(rest []provider.Synthesis, d time.Duration) {
		s.t.Clock.AfterFunc(d, func() {
			if s.ctx.Err() != nil && !s.t.IgnoreCancel {
				return
			}
			s.sink(rest[0])
			if len(rest) > 1 {
				deliver(rest[1:], s.t.ChunkEvery)
			}
		})
	}
	deliver(chunks, s.t.FirstAudio)
	return nil
}

// wordMarks returns a timestamp at the end of each space-separated word
// of text, perRune samples per code point.
func wordMarks(text string, perRune int) []provider.WordMark {
	var marks []provider.WordMark
	n, in := 0, false
	for _, r := range text {
		if r == ' ' {
			if in {
				marks = append(marks, provider.WordMark{End: n, Sample: n * perRune})
			}
			in = false
		} else {
			in = true
		}
		n++
	}
	if in {
		marks = append(marks, provider.WordMark{End: n, Sample: n * perRune})
	}
	return marks
}

// Tone returns n samples of a sine wave at freq Hz, at half amplitude.
func tone(n int, freq float64, rate int) []int16 {
	pcm := make([]int16, n)
	for i := range pcm {
		pcm[i] = int16(math.Round(16383 * math.Sin(2*math.Pi*freq*float64(i)/float64(rate))))
	}
	return pcm
}

// Fixture builds inbound 16 kHz PCM from silence and tone spans.
type Fixture struct {
	pcm []int16
}

// Silence appends d of silence.
func (f *Fixture) Silence(d time.Duration) *Fixture {
	f.pcm = append(f.pcm, make([]int16, samples(d))...)
	return f
}

// Speech appends d of a 200 Hz tone, which VAD counts as speech.
func (f *Fixture) Speech(d time.Duration) *Fixture {
	f.pcm = append(f.pcm, tone(samples(d), 200, audio.InRate)...)
	return f
}

// PCM returns the fixture's audio.
func (f *Fixture) PCM() []int16 { return f.pcm }

func samples(d time.Duration) int {
	return int(d / audio.FrameDuration * audio.InFrameSamples)
}
