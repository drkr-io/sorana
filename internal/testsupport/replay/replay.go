// Package replay is the Seam A Session replay harness. It runs a scripted
// scenario (an inbound PCM fixture, fake providers, the echo test Agent) on
// the virtual clock and renders a canonical event log: the controller's
// decisions, every engine-to-Agent message, and the published-audio
// timeline.
package replay

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/audio"
	"drkr.io/sorana/expression"
	"drkr.io/sorana/internal/core"
	"drkr.io/sorana/internal/provider/perr"
	"drkr.io/sorana/internal/provider/transcribe"
	"drkr.io/sorana/internal/session"
	"drkr.io/sorana/internal/telemetry"
	"drkr.io/sorana/internal/testsupport/echoagent"
	"drkr.io/sorana/internal/testsupport/fake"
	"drkr.io/sorana/internal/testsupport/vclock"
	"drkr.io/sorana/internal/timeline"
	"drkr.io/sorana/internal/usage"
	"drkr.io/sorana/provider"
)

// Scenario is one scripted Session.
type Scenario struct {
	// Inbound is the Participant's 16 kHz audio.
	Inbound []int16
	// EndOfTurn lists the turn detector's scores, one per scored VAD stop.
	EndOfTurn []float32
	// NoTurnDetector runs the Session without a turn detector.
	NoTurnDetector bool
	// Transcripts lists the batch ASR results, one per segment.
	Transcripts []string
	// Stream, if set, replaces Transcripts with a streaming ASR whose
	// results can carry an endpointing hint and a detected language.
	Stream     []provider.Transcript
	ASRLatency time.Duration
	// WordEvery makes the streaming ASR send a partial with one more word
	// per WordEvery of audio.
	WordEvery time.Duration
	// AgentLatency is the echo Agent's reply delay.
	AgentLatency time.Duration
	// Script lists Agent messages sent at fixed times besides the echo
	// replies; Run sets their Session ID.
	Script []Step
	// Language is the call's language; empty means the default.
	Language string
	// TurnTaking overrides turn-taking settings; zero fields are defaults.
	TurnTaking session.TurnTaking
	// TTS configures the fake synthesiser; its Clock is set by Run.
	TTS fake.TTS
	// Network lists the SFU round-trip times the transport reports, from
	// the given times; zero before the first.
	Network []NetworkStep
	// Scheduling overrides scheduling settings; zero fields are defaults.
	Scheduling session.Scheduling
	// Reactions configures the Reaction lane; its Library is usually
	// toneLibrary.
	Reactions session.Reactions
	// Prosody enables acoustic.observation.
	Prosody bool
	// FailTTS makes every synthesis fail before any audio, with a
	// connection error unless TTSError is set.
	FailTTS bool
	// TTSError is the error FailTTS fails with, such as an exhausted
	// quota.
	TTSError error
	// ASRErrors fails the batch ASR's nth request with ASRErrors[n] when
	// that is not nil.
	ASRErrors []error
	// Participants lists remote participant identities joining and
	// leaving.
	Participants []ParticipantStep
	// Notices lists local notices the engine plays.
	Notices []NoticeStep
	// End, if set, ends the Session from outside.
	End *EndStep
	// Shutdown, if set, shuts the Session down as the daemon does on
	// SIGTERM.
	Shutdown *ShutdownStep
	// Duration is how much virtual time the replay covers.
	Duration time.Duration
	// Telemetry, if set, records the replay's checkpoints, spans,
	// metrics and log lines; it leaves the event log unchanged.
	Telemetry *telemetry.Telemetry
	// Timelines, if set, records the replay's timeline; it leaves the
	// event log unchanged.
	Timelines *timeline.Store
	// Recorded, if set, replaces the scripted turn detector, ASR and TTS
	// with the results recorded in a timeline; see FromTimeline.
	Recorded *timeline.Timeline
	// NoEcho runs without the echo Agent: only Script messages reach the
	// Session.
	NoEcho bool
	// Usage, if set, accounts usage on a Ledger with these options, whose
	// Clock Run sets, and runs the batch ASR and the TTS, both named
	// "fake", under the reliability policy with the Ledger as its Meter.
	// The Session then sends usage.summary. With Recorded, the recorded
	// provider requests are recorded on the Ledger instead.
	Usage *usage.Options
	// Connection lists changes of the Agent's connection.
	Connection []ConnectionStep
	// Speculation configures speculation; its DaySpent is set by Run
	// from DraftsSpent.
	Speculation session.Speculation
	// Drafts: the Agent announced the "drafts" feature; the echo Agent
	// answers Drafts.
	Drafts bool
	// DraftsSpent lists the times at which a per-day Draft cap is spent
	// when the Session asks.
	DraftsSpent []time.Duration
}

// ConnectionStep reports a change of the Agent's connection: lost,
// resumed or gone for good.
type ConnectionStep struct {
	At    time.Duration
	Event timeline.Connection
}

// Step is one scripted Agent message.
type Step struct {
	At  time.Duration
	Msg *soranav1.AgentMessage
}

// NetworkStep sets the transport's round-trip time at a point in the
// replay.
type NetworkStep struct {
	At  time.Duration
	RTT time.Duration
}

// ParticipantStep reports a remote participant identity joining or
// leaving.
type ParticipantStep struct {
	At       time.Duration
	Identity string
	Left     bool
}

// NoticeStep plays a local notice.
type NoticeStep struct {
	At   time.Duration
	Kind string
}

// EndStep ends the Session from outside, as CallControl.Detach or a lost
// call does, with reason.
type EndStep struct {
	At     time.Duration
	Reason soranav1.SessionStateReason
}

// ShutdownStep shuts the Session down, as a daemon shutdown does.
type ShutdownStep struct {
	At time.Duration
}

// failingTTS fails every synthesis through its sink.
type failingTTS struct {
	clk *vclock.Clock
	err error
}

func (f failingTTS) Open(_ context.Context, sink func(provider.Synthesis)) (provider.SynthesisStream, error) {
	return failingStream{clk: f.clk, sink: sink, err: f.err}, nil
}

type failingStream struct {
	clk  *vclock.Clock
	sink func(provider.Synthesis)
	err  error
}

func (s failingStream) Write(string, []expression.Placement) (int, error) { return 0, nil }

func (s failingStream) Close() error {
	s.clk.AfterFunc(100*time.Millisecond, func() {
		s.sink(provider.Synthesis{Final: true, Err: s.err})
	})
	return nil
}

// Echo is the reference scenario: the user speaks, hesitates (the turn
// detector scores 0.30, so the Turn is held), resumes, and stops (0.80,
// committed). The echo Agent repeats the transcript and the Response's
// audio is published to completion.
func Echo() Scenario {
	var in fake.Fixture
	in.Silence(500 * time.Millisecond).
		Speech(1200 * time.Millisecond).
		Silence(700 * time.Millisecond).
		Speech(900 * time.Millisecond).
		Silence(4 * time.Second)
	return Scenario{
		Inbound:      in.PCM(),
		EndOfTurn:    []float32{0.30, 0.80},
		Transcripts:  []string{"hello there", "how are you"},
		ASRLatency:   250 * time.Millisecond,
		AgentLatency: 400 * time.Millisecond,
		TTS: fake.TTS{
			FramesPerRune: 3,
			ChunkFrames:   25,
			FirstAudio:    150 * time.Millisecond,
			ChunkEvery:    300 * time.Millisecond,
		},
		Duration: 8 * time.Second,
	}
}

// Run replays s once and returns its canonical event log.
func Run(s Scenario) (string, error) {
	tr := vclock.NewTracker()
	clk := vclock.New(tr)
	tts := s.TTS
	tts.Clock = clk
	cfg := core.Config{
		Clock: clk,
		VAD:   fake.VAD{Threshold: 500},
		ASR: transcribe.FromBatch(&fake.BatchASR{
			Texts: s.Transcripts, Errs: s.ASRErrors, Latency: s.ASRLatency, Sleep: clk.Sleep,
		}, transcribe.BatchOptions{Counter: tr}),
		TTS:         &tts,
		TurnTaking:  s.TurnTaking,
		Scheduling:  s.Scheduling,
		Reactions:   s.Reactions,
		Prosody:     s.Prosody,
		Counter:     tr,
		Telemetry:   s.Telemetry,
		Timelines:   s.Timelines,
		Speculation: s.Speculation,
	}
	if len(s.DraftsSpent) > 0 {
		cfg.Speculation.DaySpent = func() bool {
			return slices.Contains(s.DraftsSpent, clk.Now().Sub(vclock.Epoch))
		}
	}
	if s.FailTTS {
		err := s.TTSError
		if err == nil {
			err = &perr.Error{Kind: perr.TTS, Provider: "fake", Class: perr.Transient, Err: errors.New("connection reset")}
		}
		cfg.TTS = failingTTS{clk: clk, err: err}
	}
	if !s.NoTurnDetector {
		cfg.Turn = &fake.TurnDetector{Scores: s.EndOfTurn}
	}
	if s.Stream != nil {
		cfg.ASR = &fake.ASR{Clock: clk, Results: s.Stream, Latency: s.ASRLatency, WordEvery: s.WordEvery}
	}
	if s.Recorded != nil {
		cfg.Turn, cfg.ASR, cfg.TTS = recordedProviders(s.Recorded, clk)
	}
	if s.Usage != nil {
		meter := meteredProviders
		if s.Recorded != nil {
			meter = recordedUsage
		}
		ledger, err := meter(&cfg, s, clk, tr)
		if err != nil {
			return "", err
		}
		defer func() { _ = ledger.Close() }()
	}
	eng, err := core.New(cfg)
	if err != nil {
		return "", err
	}

	tp := fake.NewTransport(clk, s.Inbound)
	for _, n := range s.Network {
		clk.AfterFunc(n.At, func() { tp.SetRTT(n.RTT) })
	}
	agent := echoagent.New(clk, s.AgentLatency)
	// lines is written only on the controller goroutine and read after the
	// Session has ended.
	var lines []string
	at := func() string { return fmt.Sprintf("%6dms ", clk.Now().Sub(vclock.Epoch).Milliseconds()) }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sess, err := eng.NewSession(ctx, core.SessionConfig{
		ID:          "s1",
		Participant: "caller",
		Language:    s.Language,
		Transport:   tp,
		Agent: func(m *soranav1.EngineMessage) {
			lines = append(lines, at()+"-> "+describe(m))
			if !s.NoEcho {
				agent.Deliver(m)
			}
		},
		Trace:  func(l string) { lines = append(lines, l) },
		Drafts: s.Drafts,
	})
	if err != nil {
		return "", err
	}
	agent.Connect(sess.Send)
	for _, st := range s.Script {
		m := st.Msg
		m.SessionId = "s1"
		clk.AfterFunc(st.At, func() { sess.Send(m) })
	}
	for _, p := range s.Participants {
		clk.AfterFunc(p.At, func() {
			if p.Left {
				sess.ParticipantLeft(p.Identity)
			} else {
				sess.ParticipantJoined(p.Identity)
			}
		})
	}
	for _, n := range s.Notices {
		clk.AfterFunc(n.At, func() { sess.Notice(n.Kind) })
	}
	if e := s.End; e != nil {
		clk.AfterFunc(e.At, func() { sess.End(e.Reason) })
	}
	if sd := s.Shutdown; sd != nil {
		clk.AfterFunc(sd.At, sess.Shutdown)
	}
	for _, c := range s.Connection {
		clk.AfterFunc(c.At, func() {
			switch c.Event {
			case timeline.ConnectionLost:
				sess.AgentLost()
			case timeline.ConnectionResumed:
				sess.AgentResumed()
			case timeline.ConnectionGone:
				sess.AgentGone()
			}
		})
	}

	runErr := clk.RunFor(s.Duration)
	if err := sess.Close(); err != nil {
		return "", err
	}
	if runErr != nil {
		return "", runErr
	}

	var b strings.Builder
	for _, l := range lines {
		b.WriteString(l)
		b.WriteByte('\n')
	}
	writeAudio(&b, tp.Published())
	return b.String(), nil
}

func describe(m *soranav1.EngineMessage) string {
	head := fmt.Sprintf("seq=%d session=%s ", m.GetSeq(), m.GetSessionId())
	switch p := m.GetPayload().(type) {
	case *soranav1.EngineMessage_TurnTranscript:
		t := p.TurnTranscript
		s := head + fmt.Sprintf("turn.transcript turn=%s revision=%d committed=%t participant=%s text=%q",
			t.GetTurnId(), t.GetRevision(), t.GetCommitted(), t.GetParticipantIdentity(), t.GetText())
		if t.GetGap() {
			s += " gap=true"
		}
		if c := t.GetConfirmedDraftRevision(); c != 0 {
			s += fmt.Sprintf(" confirmed_draft_revision=%d", c)
		}
		return s
	case *soranav1.EngineMessage_TurnDraft:
		d := p.TurnDraft
		return head + fmt.Sprintf("turn.draft turn=%s revision=%d participant=%s text=%q",
			d.GetTurnId(), d.GetRevision(), d.GetParticipantIdentity(), d.GetText())
	case *soranav1.EngineMessage_ProviderError:
		e := p.ProviderError
		return head + fmt.Sprintf("provider.error kind=%s provider=%s class=%s ref=%s status=%d code=%s turn_dropped=%t",
			e.GetKind(), e.GetProvider(), e.GetClass(), e.GetRefId(), e.GetStatus(), e.GetCode(), e.GetTurnDropped())
	case *soranav1.EngineMessage_ResponseState:
		r := p.ResponseState
		s := head + fmt.Sprintf("response.state response=%s state=%s reason=%s",
			r.GetResponseId(), r.GetState(), r.GetReason())
		if t := r.GetInterruptingTurnId(); t != "" {
			s += " interrupting_turn=" + t
		}
		return s
	case *soranav1.EngineMessage_TurnStarted:
		t := p.TurnStarted
		return head + fmt.Sprintf("turn.started turn=%s participant=%s", t.GetTurnId(), t.GetParticipantIdentity())
	case *soranav1.EngineMessage_TurnReopened:
		t := p.TurnReopened
		return head + fmt.Sprintf("turn.reopened turn=%s revision=%d", t.GetTurnId(), t.GetRevision())
	case *soranav1.EngineMessage_SessionStarted:
		st := p.SessionStarted
		c := st.GetCapabilities()
		s := head + fmt.Sprintf("session.started participants=%v language=%s acoustic_observation=%t emotion_inference=%t reaction_kinds=%v",
			st.GetParticipants(), st.GetLanguage(), c.GetAcousticObservation(), c.GetEmotionInference(), c.GetReactionKinds())
		if c.GetSpeculation() {
			s += " speculation=true"
		}
		return s
	case *soranav1.EngineMessage_SessionState:
		st := p.SessionState
		return head + fmt.Sprintf("session.state state=%s reason=%s", st.GetState(), st.GetReason())
	case *soranav1.EngineMessage_ParticipantJoined:
		return head + "participant.joined participant=" + p.ParticipantJoined.GetParticipantIdentity()
	case *soranav1.EngineMessage_ParticipantLeft:
		return head + "participant.left participant=" + p.ParticipantLeft.GetParticipantIdentity()
	case *soranav1.EngineMessage_ReactionResult:
		r := p.ReactionResult
		return head + fmt.Sprintf("reaction.result reaction=%s outcome=%s", r.GetReactionId(), r.GetOutcome())
	case *soranav1.EngineMessage_SessionError:
		e := p.SessionError
		return head + fmt.Sprintf("session.error code=%s ref=%s", e.GetCode(), e.GetRefId())
	case *soranav1.EngineMessage_AcousticObservation:
		a := p.AcousticObservation
		s := head + fmt.Sprintf("acoustic.observation turn=%s revision=%d baseline_turns=%d speech_ms=%d voiced_ms=%d pauses=%d",
			a.GetTurnId(), a.GetRevision(), a.GetBaselineTurns(), a.GetSpeechMs(), a.GetVoicedMs(), a.GetPauseCount())
		// Feature values are floating point, which may round differently
		// across architectures; the log names the features present and
		// whether each is z-scored.
		s += " features="
		for i, f := range a.GetFeatures() {
			if i > 0 {
				s += ","
			}
			s += strings.ToLower(strings.TrimPrefix(f.GetKind().String(), "PROSODY_FEATURE_KIND_"))
			if f.Z != nil {
				s += "(z)"
			}
		}
		return s
	case *soranav1.EngineMessage_UsageSummary:
		return head + describeUsage(p.UsageSummary)
	case *soranav1.EngineMessage_DeliveryReport:
		d := p.DeliveryReport
		return head + fmt.Sprintf("delivery.report response=%s generated=%d submitted=%d synthesised=%d published=%d heard=%d heard_ms=%d confidence=%s heard_prefix=%q unheard=%q",
			d.GetResponseId(), d.GetGeneratedOffset(), d.GetSubmittedOffset(), d.GetSynthesisedOffset(),
			d.GetPublishedOffset(), d.GetHeardOffset(), d.GetHeardMs(), d.GetConfidence(),
			d.GetHeardPrefix(), d.GetUnheardRemainder())
	default:
		return head + fmt.Sprintf("%T", p)
	}
}

// writeAudio renders the published frames as runs of contiguous 20 ms
// frames, each with its time span, frame count and a hash of its samples.
func writeAudio(b *strings.Builder, frames []fake.Published) {
	for i := 0; i < len(frames); {
		j := i + 1
		for j < len(frames) && frames[j].At.Sub(frames[j-1].At) == audio.FrameDuration {
			j++
		}
		h := sha256.New()
		for _, f := range frames[i:j] {
			_ = binary.Write(h, binary.LittleEndian, []int16(f.Frame))
		}
		start := frames[i].At.Sub(vclock.Epoch)
		end := frames[j-1].At.Sub(vclock.Epoch) + audio.FrameDuration
		fmt.Fprintf(b, "audio %dms..%dms frames=%d sha256=%x\n",
			start.Milliseconds(), end.Milliseconds(), j-i, h.Sum(nil))
		i = j
	}
}
