// Package core is the engine behind the public engine package: a core
// Engine holds the clock, providers and every tunable shared by its
// Sessions and starts Sessions on them. The daemon and replay drive it
// directly; embedders use drkr.io/sorana/engine.
package core

import (
	"context"
	"errors"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/clock"
	"drkr.io/sorana/internal/inbox"
	"drkr.io/sorana/internal/session"
	"drkr.io/sorana/internal/telemetry"
	"drkr.io/sorana/internal/timeline"
	"drkr.io/sorana/internal/usage"
	"drkr.io/sorana/provider"
	"drkr.io/sorana/transport"
)

// Config holds what every Session of an Engine shares.
type Config struct {
	// Clock defaults to the wall clock.
	Clock clock.Clock
	VAD   provider.VAD
	// Turn is optional: without a turn detector, Turns commit on the
	// hesitation timeout or the provider hint.
	Turn provider.TurnDetector
	ASR  provider.Transcriber
	TTS  provider.Synthesizer
	// TurnTaking holds the turn-taking timings, default language and
	// turn-detector language allow-list; zero fields take the defaults.
	TurnTaking session.TurnTaking
	// Playback holds the playback settings; zero fields take the
	// defaults.
	Playback session.Playback
	// Scheduling holds the pending-response and multiparty settings;
	// zero fields take the defaults.
	Scheduling session.Scheduling
	// Reactions holds the Reaction and notice assets and settings.
	Reactions session.Reactions
	// Prosody enables acoustic.observation with prosody features.
	Prosody bool
	// Emotion, if set, classifies each committed Turn's audio; see
	// session.Config.Emotion.
	Emotion func(ctx context.Context, speech []int16) (*soranav1.AcousticObservation, error)
	// Inference describes local VAD and turn detection for the Session
	// capabilities.
	Inference session.Inference
	// Counter is the replay in-flight counter; nil in production.
	Counter inbox.Counter
	// Telemetry records checkpoints, traces, metrics and log lines; nil
	// records nothing.
	Telemetry *telemetry.Telemetry
	// Timelines, if set, records a timeline of every Session; nil
	// records none.
	Timelines *timeline.Store
	// Usage, if set, accounts every Session's usage and sends their
	// usage.summary; nil accounts none. Pass it as the providers'
	// policy Meter too, so requests are recorded and budgets enforced.
	Usage *usage.Ledger
	// Speculation holds the speculation settings; zero fields take the
	// defaults, and real speculation is off. Without a DaySpent, a
	// Session's per-day Draft caps are Usage's.
	Speculation session.Speculation
}

// Engine starts Sessions.
type Engine struct {
	cfg Config
}

// New returns an Engine.
func New(cfg Config) (*Engine, error) {
	if cfg.VAD == nil || cfg.ASR == nil || cfg.TTS == nil {
		return nil, errors.New("core: VAD, ASR and TTS providers are required")
	}
	if cfg.Clock == nil {
		cfg.Clock = clock.Real()
	}
	return &Engine{cfg: cfg}, nil
}

// SessionConfig describes one call.
type SessionConfig struct {
	// ID is the Session ID the Agent sees.
	ID string
	// Participant is the remote Participant's stable identity.
	Participant string
	// Language is the call's BCP 47 language, from call.accept, call.dial
	// or Attach metadata; empty means the configured default.
	Language string
	// Metadata is the Integration's opaque metadata for session.started.
	Metadata  map[string]string
	Transport transport.Transport
	// Agent receives the Session's engine-to-Agent messages in seq order.
	// It must not block.
	Agent func(*soranav1.EngineMessage)
	// Trace optionally receives the controller's decisions, one line each.
	Trace func(string)
	// Drafts: the Agent announced the "drafts" feature.
	Drafts bool
}

// NewSession starts a Session that runs until ctx is done or it is closed.
// The Agent talks back through Session.Send.
func (e *Engine) NewSession(ctx context.Context, sc SessionConfig) (*session.Session, error) {
	vad := e.cfg.VAD
	if f, ok := vad.(provider.VADFactory); ok {
		vad = f.NewVAD()
	}
	// A failover list picks the Session's providers now; they serve it to
	// its end.
	asr, tts := e.cfg.ASR, e.cfg.TTS
	if f, ok := asr.(provider.TranscriberFactory); ok {
		asr = f.ForSession(sc.ID)
	}
	if f, ok := tts.(provider.SynthesizerFactory); ok {
		tts = f.ForSession(sc.ID)
	}
	tel := e.cfg.Telemetry.Session(sc.ID, sc.Participant, e.cfg.Clock)
	rec := e.cfg.Timelines.Open(e.cfg.Clock, sc.ID, sc.Participant, sc.Language)
	acct := e.cfg.Usage.Open(sc.ID)
	spec := e.cfg.Speculation
	if spec.DaySpent == nil && acct != nil {
		spec.DaySpent = acct.DraftsSpent
	}
	s, err := session.Start(ctx, session.Config{
		ID:          sc.ID,
		Participant: sc.Participant,
		Language:    sc.Language,
		Metadata:    sc.Metadata,
		Clock:       e.cfg.Clock,
		Transport:   sc.Transport,
		VAD:         vad,
		Turn:        e.cfg.Turn,
		ASR:         asr,
		TTS:         tts,
		TurnTaking:  e.cfg.TurnTaking,
		Playback:    e.cfg.Playback,
		Scheduling:  e.cfg.Scheduling,
		Reactions:   e.cfg.Reactions,
		Prosody:     e.cfg.Prosody,
		Emotion:     e.cfg.Emotion,
		Inference:   e.cfg.Inference,
		Agent:       sc.Agent,
		Counter:     e.cfg.Counter,
		Trace:       sc.Trace,
		Telemetry:   tel,
		Timeline:    rec,
		Usage:       acct,
		Speculation: spec,
		Drafts:      sc.Drafts,
	})
	if err != nil {
		tel.Close()
		rec.Close()
		acct.Close()
	}
	return s, err
}
