// Package session runs one Session: a controller goroutine that owns all
// conversation state, plus listener and speaker goroutines that keep audio
// off the controller loop (ADR 0003). Every goroutine runs under one
// supervisor tied to the Session context.
package session

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"

	"golang.org/x/sync/errgroup"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/audio"
	"drkr.io/sorana/internal/clock"
	"drkr.io/sorana/internal/inbox"
	"drkr.io/sorana/internal/redact"
	"drkr.io/sorana/internal/telemetry"
	"drkr.io/sorana/internal/timeline"
	"drkr.io/sorana/internal/usage"
	"drkr.io/sorana/provider"
	"drkr.io/sorana/transport"
)

// Config is everything a Session needs.
type Config struct {
	// ID is the Session ID sent to the Agent.
	ID string
	// Participant is the remote Participant's stable identity.
	Participant string
	// Language is the call's BCP 47 language; empty means
	// TurnTaking.Language.
	Language string
	// Metadata is the Integration's opaque metadata, sent to the Agent in
	// session.started.
	Metadata map[string]string

	Clock     clock.Clock
	Transport transport.Transport
	VAD       provider.VAD
	// Turn is the turn detector. Nil means none: Turns commit on the
	// hesitation timeout or the provider hint.
	Turn provider.TurnDetector
	ASR  provider.Transcriber
	TTS  provider.Synthesizer

	TurnTaking TurnTaking
	Playback   Playback
	Scheduling Scheduling
	Reactions  Reactions

	// Prosody enables acoustic.observation: prosody features of every
	// committed Turn, measured by a per-Session prosody.Analyzer.
	Prosody bool
	// Emotion, if set, classifies each committed Turn's audio (16 kHz)
	// and returns an AcousticObservation holding only emotion scores and
	// the model ID, or nil for none. It may block; it runs off the audio
	// path, one Turn at a time, and is safe to cancel through ctx.
	Emotion func(ctx context.Context, speech []int16) (*soranav1.AcousticObservation, error)
	// Inference describes the local VAD and turn detection, for the
	// capabilities in session.started.
	Inference Inference

	// Agent receives every engine-to-Agent message, in seq order, on the
	// controller goroutine. It must not block.
	Agent func(*soranav1.EngineMessage)

	// Counter is the replay in-flight counter; nil in production.
	Counter inbox.Counter
	// Trace, if set, receives one line per controller decision, on the
	// controller goroutine. Lines carry no transcript or Response text.
	Trace func(string)
	// Telemetry records latency checkpoints, traces and metrics, on the
	// controller goroutine; nil records nothing. The Session closes it.
	Telemetry *telemetry.Session
	// Timeline, if set, records the controller's inputs and outputs. The
	// Session closes it once its goroutines have returned; if Start fails,
	// the caller does.
	Timeline *timeline.Recorder
	// Usage, if set, accounts the Session's usage and enables
	// usage.summary every usage.SummaryEvery and at Session end. The
	// Session closes it; if Start fails, the caller does.
	Usage *usage.Account
	// Speculation holds the speculation settings; zero fields take the
	// defaults, and real speculation is off.
	Speculation Speculation
	// Drafts: the Agent announced the "drafts" feature, so it may be
	// offered Drafts if Speculation allows.
	Drafts bool
}

func (c *Config) validate() error {
	var missing []string
	for _, f := range []struct {
		name  string
		unset bool
	}{
		{"ID", c.ID == ""},
		{"Clock", c.Clock == nil},
		{"Transport", c.Transport == nil},
		{"VAD", c.VAD == nil},
		{"ASR", c.ASR == nil},
		{"TTS", c.TTS == nil},
		{"Agent", c.Agent == nil},
	} {
		if f.unset {
			missing = append(missing, f.name)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("session: missing config %v", missing)
	}
	return nil
}

// Inference describes how voice activity and turn detection run.
type Inference struct {
	// VAD names the voice activity detector: "silero", "silero-go" or
	// "energy". Empty leaves local_inference out of the capabilities.
	VAD string
	// TurnDetection: the Smart Turn detector is available.
	TurnDetection bool
	// Degraded: ONNX Runtime is absent or a model is not enabled.
	Degraded bool
}

// Session is one running call.
type Session struct {
	cancel context.CancelFunc
	group  *errgroup.Group
	ctl    *controller
	rec    *timeline.Recorder
}

// Start launches the Session's goroutines. The Session ends when ctx is
// done, Close is called, or a goroutine fails or panics; a panic ends only
// this Session.
func Start(ctx context.Context, cfg Config) (*Session, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	if r := cfg.Timeline; r != nil {
		cfg.VAD = r.VAD(cfg.VAD, speechThreshold)
		cfg.Turn = r.Turn(cfg.Turn)
		cfg.ASR = r.ASR(cfg.ASR)
		cfg.TTS = r.TTS(cfg.TTS)
		cfg.Transport = r.Transport(cfg.Transport)
		cfg.Agent = r.Agent(cfg.Agent)
		cfg.Trace = r.Trace(cfg.Trace)
		cfg.Speculation.DaySpent = r.DraftsSpent(cfg.Speculation.DaySpent)
	}
	ctx, cancel := context.WithCancel(ctx)
	g, ctx := errgroup.WithContext(ctx)
	// Providers opened under ctx take the Session's language from it.
	ctx = provider.WithLanguageHint(ctx, &provider.LanguageHint{})

	spk := newSpeaker(cfg)
	lis := newListener(cfg, &spk.duck)
	ctl := newController(ctx, cfg, lis, spk)
	ctl.stop = cancel
	spk.ctl = ctl.in
	lis.ctl = ctl.in
	var emo *inbox.Inbox[[]int16]
	if cfg.Emotion != nil {
		emo = inbox.New[[]int16](cfg.Counter)
		lis.emotion = emo
	}

	asr, err := cfg.ASR.Open(ctx, func(t provider.Transcript) {
		ctl.in.Post(inbox.Normal, transcribed{t})
	})
	if err != nil {
		cancel()
		return nil, fmt.Errorf("session: open ASR: %w", err)
	}
	lis.asr = asr
	lis.roll = newPreRoll(asr)
	err = cfg.Transport.Start(ctx, func(f audio.Frame) {
		lis.in.Post(inbox.Normal, listenerEvent{frame: f})
	})
	if err != nil {
		cancel()
		_ = asr.Close()
		return nil, fmt.Errorf("session: start transport: %w", err)
	}

	s := &Session{cancel: cancel, group: g, ctl: ctl, rec: cfg.Timeline}
	ctl.started(cfg)
	ctl.startUsage()
	supervise(g, "controller", func() error {
		ctl.in.Serve(ctx, ctl.handle)
		ctl.shutdown()
		ctl.in.Close()
		return nil
	})
	supervise(g, "listener", func() error {
		lis.in.Serve(ctx, lis.handle)
		lis.in.Close()
		return asr.Close()
	})
	supervise(g, "speaker", func() error {
		spk.in.Serve(ctx, spk.handle)
		spk.in.Close()
		return nil
	})
	if emo != nil {
		supervise(g, "emotion", func() error {
			emo.Serve(ctx, func(pcm []int16) {
				m, err := cfg.Emotion(ctx, pcm)
				ctl.in.Post(inbox.Normal, emotionResult{m: m, err: err})
			})
			return nil
		})
	}
	return s, nil
}

// Send hands an Agent message to the Session, in order. It never blocks.
// A session.hangup takes the urgent lane: hangup always wins.
func (s *Session) Send(m *soranav1.AgentMessage) {
	s.rec.AgentMessage(m)
	lane := inbox.Normal
	if m.GetSessionHangup() != nil {
		lane = inbox.Urgent
	}
	s.ctl.in.Post(lane, agentMessage{m})
}

// ParticipantJoined reports that a remote participant identity is in the
// call, on any connection. Repeats are ignored. With more than one distinct
// remote identity the Session suspends. It never blocks.
func (s *Session) ParticipantJoined(identity string) {
	s.rec.Participant(identity, false)
	s.ctl.in.Post(inbox.Normal, participantEvent{identity: identity, joined: true})
}

// ParticipantLeft reports that a remote participant identity left every
// connection. It never blocks.
func (s *Session) ParticipantLeft(identity string) {
	s.rec.Participant(identity, true)
	s.ctl.in.Post(inbox.Normal, participantEvent{identity: identity})
}

// Notice plays a local notice, one of the reaction.Notice kinds, as soon as
// no Response is publishing. The returned channel is closed once it has
// played, or at once if it has no asset; it is also closed when the Session
// ends while the notice waits. A notice requested after the Session ended
// is never played and its channel never closed, so callers also watch the
// Session's context. It never blocks.
func (s *Session) Notice(kind string) <-chan struct{} {
	done := make(chan struct{})
	s.rec.Notice(kind)
	s.ctl.in.Post(inbox.Normal, noticeRequest{kind: kind, done: done})
	return done
}

// Wait blocks until every Session goroutine has returned, and reports the
// first failure. A cancelled context is not a failure.
func (s *Session) Wait() error {
	err := s.group.Wait()
	s.rec.Close()
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

// Close ends the Session and waits for it.
func (s *Session) Close() error {
	s.cancel()
	return s.Wait()
}

func supervise(g *errgroup.Group, name string, f func() error) {
	g.Go(func() (err error) {
		defer func() {
			if r := recover(); r != nil {
				// The panic value is not printed: it may hold conversation
				// text. The stack holds only frames and argument words.
				err = fmt.Errorf("session: %s panicked: %s\n%s", name, redact.Panic(r), debug.Stack())
			}
		}()
		return f()
	})
}
