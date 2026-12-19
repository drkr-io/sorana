// Package engine is the embed entrypoint: it runs Sorana's conversation
// engine in your own process, on providers and a media transport you supply,
// without the daemon.
//
// An Engine holds the providers its Sessions share. NewSession starts one
// Session on a Transport; the Session reports to your Agent through a
// callback and takes the Agent's messages through Session.Send. Both use
// the generated sorana.v1 types of drkr.io/sorana/api/sorana/v1 (ADR 0002),
// so an embedded Session speaks the same vocabulary as the daemon's gRPC
// Agent stream.
//
// The daemon alone owns configuration files, building providers from
// configuration, the gRPC server and authentication, model downloads and
// telemetry exporters. An embedder passes already-constructed providers.
package engine

import (
	"context"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/core"
	"drkr.io/sorana/internal/session"
	"drkr.io/sorana/provider"
	"drkr.io/sorana/transport"
)

// Config holds the providers every Session of an Engine shares.
type Config struct {
	// VAD scores voice activity on each inbound frame. Required. A
	// provider.VADFactory gives each Session its own VAD.
	VAD provider.VAD
	// Turn scores whether the user finished their Turn. Optional: without
	// it, Turns commit on the hesitation timeout or the ASR's endpoint
	// hint.
	Turn provider.TurnDetector
	// ASR is the speech recognition provider. Required. A
	// provider.TranscriberFactory picks a provider per Session.
	ASR provider.Transcriber
	// TTS is the speech synthesis provider. Required. A
	// provider.SynthesizerFactory picks a provider per Session.
	TTS provider.Synthesizer
}

// Engine starts Sessions. It is safe for concurrent use.
type Engine struct {
	core *core.Engine
}

// New returns an Engine. It fails when VAD, ASR or TTS is missing.
func New(cfg Config) (*Engine, error) {
	c, err := core.New(core.Config{VAD: cfg.VAD, Turn: cfg.Turn, ASR: cfg.ASR, TTS: cfg.TTS})
	if err != nil {
		return nil, err
	}
	return &Engine{core: c}, nil
}

// SessionConfig describes one call.
type SessionConfig struct {
	// ID is the Session ID the Agent sees in every message.
	ID string
	// Participant is the remote Participant's stable identity.
	Participant string
	// Language is the call's BCP 47 language; empty means English.
	Language string
	// Metadata is the Integration's opaque metadata for session.started.
	Metadata map[string]string
	// Transport carries the call's audio. Required.
	Transport transport.Transport
	// Agent receives the Session's engine-to-Agent messages in seq order.
	// It is called from engine goroutines and must not block: hand the
	// message to a channel or queue.
	Agent func(*soranav1.EngineMessage)
	// Drafts announces that the Agent accepts the "drafts" feature: the
	// engine may offer Drafts under speculation.
	Drafts bool
}

// Session is one running call.
type Session struct {
	s *session.Session
}

// NewSession starts a Session that runs until ctx is done, the Agent
// hangs up, or it is closed. The Agent talks back through Session.Send.
func (e *Engine) NewSession(ctx context.Context, sc SessionConfig) (*Session, error) {
	s, err := e.core.NewSession(ctx, core.SessionConfig{
		ID:          sc.ID,
		Participant: sc.Participant,
		Language:    sc.Language,
		Metadata:    sc.Metadata,
		Transport:   sc.Transport,
		Agent:       sc.Agent,
		Drafts:      sc.Drafts,
	})
	if err != nil {
		return nil, err
	}
	return &Session{s: s}, nil
}

// Send hands an Agent message to the Session, in order. It never blocks.
// A session.hangup is handled ahead of queued messages.
func (s *Session) Send(m *soranav1.AgentMessage) { s.s.Send(m) }

// ParticipantJoined reports that a remote participant identity is in the
// call. Repeats are ignored. With more than one distinct remote identity
// the Session suspends. It never blocks.
func (s *Session) ParticipantJoined(identity string) { s.s.ParticipantJoined(identity) }

// ParticipantLeft reports that a remote participant identity left the
// call. It never blocks.
func (s *Session) ParticipantLeft(identity string) { s.s.ParticipantLeft(identity) }

// End ends the Session because its call ended outside Sorana: the Agent
// sees session.state ending with reason, every open Response ends with
// reason hangup, and the Session stops. It never blocks.
func (s *Session) End(reason soranav1.SessionStateReason) { s.s.End(reason) }

// Wait blocks until every Session goroutine has returned and reports the
// first failure. A cancelled context is not a failure.
func (s *Session) Wait() error { return s.s.Wait() }

// Close ends the Session and waits for it.
func (s *Session) Close() error { return s.s.Close() }
