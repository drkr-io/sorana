package telemetry

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/clock"
)

// Checkpoint event names. Turn checkpoints are events on the sorana.turn
// span, Response checkpoints events on the sorana.response span, each at
// its time on the Session's Clock.
const (
	CheckpointVADOnset         = "vad.onset"
	CheckpointLastVoiced       = "vad.last_voiced"
	CheckpointVADStop          = "vad.stop"
	CheckpointSmartTurn        = "smart_turn.decision"
	CheckpointASRFirstPartial  = "asr.first_partial"
	CheckpointASRFinal         = "asr.final"
	CheckpointCommit           = "turn.commit"
	CheckpointReopen           = "turn.reopen"
	CheckpointAgentDispatch    = "agent.dispatch"
	CheckpointFirstDelta       = "response.first_delta"
	CheckpointFirstSegment     = "response.first_segment"
	CheckpointTTSFirstPCM      = "tts.first_pcm"
	CheckpointFirstPublished   = "playback.first_frame"
	CheckpointHeardStart       = "playback.heard_start"
	CheckpointDuck             = "playback.duck"
	CheckpointPause            = "playback.pause"
	CheckpointCancel           = "playback.cancel"
	CheckpointPublisherSilence = "playback.silence"
)

// Session records one Session's checkpoints, spans, metrics and log lines.
// Only the Session's controller goroutine calls it; every method on a nil
// *Session does nothing, so a Session without telemetry pays one branch
// per call.
type Session struct {
	t   *Telemetry
	clk clock.Clock
	id  string
	log *slog.Logger

	// turns are the Turns whose spans are open, oldest first.
	turns []*turnRec
	// responses are the Responses whose spans are open.
	responses []*respRec
	// overlapAt is the onset of the latest speech during playback.
	overlapAt time.Time
	// interruptAt is the onset of an interruption that ducked playback
	// and awaits publisher silence; zero when none.
	interruptAt time.Time
	// silencing are Responses ducked, paused or cancelled that await
	// publisher silence.
	silencing []*respRec

	turnCount, unanswered int
	closed                bool
}

type turnRec struct {
	id   string
	ctx  context.Context
	span trace.Span
	// lastVoiced and vadStop are the latest segment's; voiced is
	// lastVoiced anchored at the last commit.
	lastVoiced, vadStop, voiced time.Time
	dispatched                  time.Time
	committed                   bool
	partial                     bool // first partial recorded
	agentStaged                 bool // agent stage recorded since the commit
	answered                    bool // a non-filler Response was published
	asr                         []asrRec
}

type asrRec struct {
	segment int
	start   time.Time
	span    trace.Span
}

type respRec struct {
	id, turn string
	filler   bool
	ctx      context.Context
	span     trace.Span
	tts      trace.Span

	delta, submitted, firstPCM, published time.Time
	// ended: the Response reached a terminal state; its span ends at
	// publisher silence when it awaits one.
	ended bool
}

// Session starts recording a Session. Participant is logged only as a
// pseudonym. A nil *Telemetry returns a nil *Session.
func (t *Telemetry) Session(id, participant string, clk clock.Clock) *Session {
	if t == nil {
		return nil
	}
	s := &Session{t: t, clk: clk, id: id, log: t.log.With("session_id", id)}
	t.sessionsActive.Add(context.Background(), 1)
	s.log.Info("session started", slog.Any("participant", Identifier(participant)))
	return s
}

func (s *Session) at(tm time.Time) trace.EventOption { return trace.WithTimestamp(tm) }

func (s *Session) turn(id string) *turnRec {
	if id == "" {
		return nil
	}
	for _, t := range s.turns {
		if t.id == id {
			return t
		}
	}
	return nil
}

func (s *Session) response(id string) *respRec {
	for _, r := range s.responses {
		if r.id == id {
			return r
		}
	}
	return nil
}

// TurnStarted opens a Turn's trace at its VAD onset. Overlapped means the
// Turn began as speech during playback; its onset is then that speech's.
// Every earlier Turn's span ends.
func (s *Session) TurnStarted(id string, overlapped bool) {
	if s == nil {
		return
	}
	now := s.clk.Now()
	onset := now
	if overlapped && !s.overlapAt.IsZero() {
		onset = s.overlapAt
	}
	s.overlapAt = time.Time{}
	for len(s.turns) > 0 {
		s.finish(s.turns[0], now)
	}
	ctx, span := s.t.tracer.Start(context.Background(), "sorana.turn",
		trace.WithNewRoot(), trace.WithTimestamp(onset),
		trace.WithAttributes(attribute.String("session_id", s.id), attribute.String("turn_id", id)))
	span.AddEvent(CheckpointVADOnset, s.at(onset))
	s.turns = append(s.turns, &turnRec{id: id, ctx: ctx, span: span})
	s.turnCount++
}

// TurnReopened records that the last committed Turn continues under a
// later revision.
func (s *Session) TurnReopened(id string) {
	if s == nil {
		return
	}
	if t := s.turn(id); t != nil {
		t.committed = false
		t.span.AddEvent(CheckpointReopen, s.at(s.clk.Now()))
	}
}

// VADStopped records a segment's VAD stop, silence after its last voiced
// frame, and whether the turn detector scored it. The segment's ASR span
// starts.
func (s *Session) VADStopped(turn string, segment int, scored bool, silence time.Duration) {
	if s == nil {
		return
	}
	t := s.turn(turn)
	if t == nil {
		return
	}
	now := s.clk.Now()
	t.lastVoiced = now.Add(-silence)
	t.vadStop = now
	t.span.AddEvent(CheckpointLastVoiced, s.at(t.lastVoiced))
	t.span.AddEvent(CheckpointVADStop, s.at(now))
	if scored {
		t.span.AddEvent(CheckpointSmartTurn, s.at(now))
	}
	_, span := s.t.tracer.Start(t.ctx, "sorana.provider.asr", trace.WithTimestamp(now),
		trace.WithAttributes(attribute.String("session_id", s.id), attribute.Int("segment", segment)))
	t.asr = append(t.asr, asrRec{segment: segment, start: now, span: span})
}

// Partial records the open Turn's first partial transcript.
func (s *Session) Partial() {
	if s == nil || len(s.turns) == 0 {
		return
	}
	t := s.turns[len(s.turns)-1]
	if t.committed || t.partial {
		return
	}
	t.partial = true
	t.span.AddEvent(CheckpointASRFirstPartial, s.at(s.clk.Now()))
}

// Transcribed records a segment's final transcript, or its failure.
func (s *Session) Transcribed(turn string, segment int, failed bool) {
	if s == nil {
		return
	}
	t := s.turn(turn)
	if t == nil {
		return
	}
	now := s.clk.Now()
	t.span.AddEvent(CheckpointASRFinal, s.at(now))
	for i, a := range t.asr {
		if a.segment != segment {
			continue
		}
		if failed {
			a.span.SetStatus(codes.Error, "transcription failed")
		} else {
			s.t.recordStage(StageASR, now.Sub(a.start))
		}
		a.span.End(trace.WithTimestamp(now))
		t.asr = slices.Delete(t.asr, i, i+1)
		return
	}
}

// Committed records a Turn's commit and its dispatch to the Agent. The
// headline latency is anchored to this revision's last voiced frame.
func (s *Session) Committed(turn string) {
	if s == nil {
		return
	}
	t := s.turn(turn)
	if t == nil {
		return
	}
	now := s.clk.Now()
	t.committed, t.agentStaged = true, false
	t.voiced, t.dispatched = t.lastVoiced, now
	t.span.AddEvent(CheckpointCommit, s.at(now))
	t.span.AddEvent(CheckpointAgentDispatch, s.at(now))
	if !t.vadStop.IsZero() {
		s.t.recordStage(StageTurnDecision, now.Sub(t.vadStop))
	}
	s.log.LogAttrs(t.ctx, slog.LevelDebug, "turn committed", slog.String("turn_id", t.id))
}

// ResponseStarted opens a Response's span, in its Turn's trace when it
// answers an open Turn. A filler Response never counts toward the
// response latency.
func (s *Session) ResponseStarted(id, turn string, filler bool) {
	if s == nil {
		return
	}
	parent := context.Background()
	if t := s.turn(turn); t != nil {
		parent = t.ctx
	}
	ctx, span := s.t.tracer.Start(parent, "sorana.response", trace.WithTimestamp(s.clk.Now()),
		trace.WithAttributes(
			attribute.String("session_id", s.id),
			attribute.String("response_id", id),
			attribute.String("turn_id", turn),
			attribute.Bool("filler", filler),
		))
	s.responses = append(s.responses, &respRec{id: id, turn: turn, filler: filler, ctx: ctx, span: span})
}

// Delta records a Response's first response.delta; the Turn's first one
// closes the agent stage.
func (s *Session) Delta(id string) {
	if s == nil {
		return
	}
	r := s.response(id)
	if r == nil || !r.delta.IsZero() {
		return
	}
	r.delta = s.clk.Now()
	r.span.AddEvent(CheckpointFirstDelta, s.at(r.delta))
	if t := s.turn(r.turn); t != nil && t.committed && !t.agentStaged {
		t.agentStaged = true
		s.t.recordStage(StageAgent, r.delta.Sub(t.dispatched))
	}
}

// Submitted records a Response's first speakable Segment written to the
// TTS; its TTS span starts.
func (s *Session) Submitted(id string) {
	if s == nil {
		return
	}
	r := s.response(id)
	if r == nil || !r.submitted.IsZero() {
		return
	}
	r.submitted = s.clk.Now()
	r.span.AddEvent(CheckpointFirstSegment, s.at(r.submitted))
	if !r.delta.IsZero() {
		s.t.recordStage(StageSegmenter, r.submitted.Sub(r.delta))
	}
	_, r.tts = s.t.tracer.Start(r.ctx, "sorana.provider.tts", trace.WithTimestamp(r.submitted),
		trace.WithAttributes(attribute.String("session_id", s.id), attribute.String("response_id", id)))
}

// Synthesized records a chunk of a Response's audio; final ends its TTS
// span.
func (s *Session) Synthesized(id string, final bool) {
	if s == nil {
		return
	}
	r := s.response(id)
	if r == nil {
		return
	}
	now := s.clk.Now()
	if r.firstPCM.IsZero() {
		r.firstPCM = now
		r.span.AddEvent(CheckpointTTSFirstPCM, s.at(now))
		if !r.submitted.IsZero() {
			s.t.recordStage(StageTTS, now.Sub(r.submitted))
		}
	}
	if final {
		s.endTTS(r, now)
	}
}

// Published records a Response's first published frame; heardDelay is
// the estimated delay until the user hears it. The first non-filler
// Response published for a committed Turn sets its response latency.
func (s *Session) Published(id string, heardDelay time.Duration) {
	if s == nil {
		return
	}
	r := s.response(id)
	if r == nil || !r.published.IsZero() {
		return
	}
	now := s.clk.Now()
	r.published = now
	r.span.AddEvent(CheckpointFirstPublished, s.at(now))
	r.span.AddEvent(CheckpointHeardStart, s.at(now.Add(heardDelay)))
	if !r.firstPCM.IsZero() {
		s.t.recordStage(StagePlayout, now.Sub(r.firstPCM))
	}
	t := s.turn(r.turn)
	if r.filler || t == nil || !t.committed || t.answered || t.voiced.IsZero() {
		return
	}
	t.answered = true
	d := now.Sub(t.voiced)
	s.t.responseLatency.Record(context.Background(), d.Seconds())
	t.span.SetAttributes(attribute.Float64("response_latency_s", d.Seconds()), attribute.String("answered_by", r.id))
}

// Overlap records the onset of speech during playback.
func (s *Session) Overlap() {
	if s == nil {
		return
	}
	s.overlapAt = s.clk.Now()
}

// Ducked records that speech during playback ducked Response id; the
// interruption awaits publisher silence.
func (s *Session) Ducked(id string) {
	if s == nil {
		return
	}
	now := s.clk.Now()
	if !s.overlapAt.IsZero() {
		s.interruptAt = s.overlapAt
		s.t.duckLatency.Record(context.Background(), now.Sub(s.overlapAt).Seconds())
	}
	s.mark(id, CheckpointDuck, now)
}

// Paused records that Response id's playback was paused.
func (s *Session) Paused(id string) {
	if s == nil {
		return
	}
	s.mark(id, CheckpointPause, s.clk.Now())
}

// CancelRequested records that Response id's playback was cancelled.
func (s *Session) CancelRequested(id string) {
	if s == nil {
		return
	}
	s.mark(id, CheckpointCancel, s.clk.Now())
}

func (s *Session) mark(id, checkpoint string, now time.Time) {
	r := s.response(id)
	if r == nil {
		return
	}
	r.span.AddEvent(checkpoint, s.at(now))
	if !slices.Contains(s.silencing, r) {
		s.silencing = append(s.silencing, r)
	}
}

// Silence records that the publisher went silent after a duck, pause or
// cancellation: it published its last frame for them.
func (s *Session) Silence() {
	if s == nil {
		return
	}
	now := s.clk.Now()
	if !s.interruptAt.IsZero() {
		s.t.silenceLatency.Record(context.Background(), now.Sub(s.interruptAt).Seconds())
		s.interruptAt = time.Time{}
	}
	for _, r := range s.silencing {
		r.span.AddEvent(CheckpointPublisherSilence, s.at(now))
		if r.ended {
			r.span.End(trace.WithTimestamp(now))
		}
	}
	s.silencing = s.silencing[:0]
}

// FramesDropped counts n outbound frames dropped.
func (s *Session) FramesDropped(n int) {
	if s == nil || n <= 0 {
		return
	}
	s.t.framesDropped.Add(context.Background(), int64(n))
}

// ResponseEnded records a Response's terminal state. Its Turn's trace
// ends once the Turn is answered and none of its Responses is open.
func (s *Session) ResponseEnded(id string, state soranav1.ResponseStateKind, reason soranav1.ResponseEndReason) {
	if s == nil {
		return
	}
	r := s.response(id)
	if r == nil {
		return
	}
	now := s.clk.Now()
	st := enumName(state.String(), "RESPONSE_STATE_KIND_")
	rs := enumName(reason.String(), "RESPONSE_END_REASON_")
	r.span.SetAttributes(attribute.String("state", st), attribute.String("reason", rs))
	s.endTTS(r, now)
	s.responses = slices.DeleteFunc(s.responses, func(x *respRec) bool { return x == r })
	r.ended = true
	if !slices.Contains(s.silencing, r) {
		r.span.End(trace.WithTimestamp(now))
	}
	s.log.LogAttrs(r.ctx, slog.LevelDebug, "response ended",
		slog.String("turn_id", r.turn), slog.String("response_id", r.id),
		slog.String("state", st), slog.String("reason", rs), slog.Bool("filler", r.filler))
	t := s.turn(r.turn)
	if t == nil || !t.answered {
		return
	}
	for _, x := range s.responses {
		if x.turn == t.id {
			return
		}
	}
	s.finish(t, now)
}

func (s *Session) endTTS(r *respRec, now time.Time) {
	if r.tts != nil {
		r.tts.End(trace.WithTimestamp(now))
		r.tts = nil
	}
}

// finish ends t's trace; a committed Turn nothing answered counts as
// unanswered.
func (s *Session) finish(t *turnRec, now time.Time) {
	if t.committed && !t.answered {
		s.unanswered++
		s.t.unanswered.Add(context.Background(), 1)
	}
	t.span.SetAttributes(attribute.Bool("answered", t.answered))
	for _, a := range t.asr {
		a.span.End(trace.WithTimestamp(now))
	}
	t.span.End(trace.WithTimestamp(now))
	s.turns = slices.DeleteFunc(s.turns, func(x *turnRec) bool { return x == t })
}

// Close ends every open span and the Session's count. It is idempotent.
func (s *Session) Close() {
	if s == nil || s.closed {
		return
	}
	s.closed = true
	now := s.clk.Now()
	for _, r := range s.responses {
		s.endTTS(r, now)
		r.span.End(trace.WithTimestamp(now))
	}
	for _, r := range s.silencing {
		if r.ended {
			r.span.End(trace.WithTimestamp(now))
		}
	}
	s.responses, s.silencing = nil, nil
	for len(s.turns) > 0 {
		s.finish(s.turns[0], now)
	}
	s.t.sessionsActive.Add(context.Background(), -1)
	s.log.Info("session ended", slog.Int("turns", s.turnCount), slog.Int("turns_unanswered", s.unanswered))
}

func enumName(s, prefix string) string {
	return strings.ToLower(strings.TrimPrefix(s, prefix))
}
