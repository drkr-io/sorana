package session

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/expression"
	"drkr.io/sorana/internal/clock"
	"drkr.io/sorana/internal/inbox"
	"drkr.io/sorana/internal/provider/perr"
	"drkr.io/sorana/internal/speech/text"
	"drkr.io/sorana/internal/telemetry"
	"drkr.io/sorana/internal/usage"
	"drkr.io/sorana/provider"
	"drkr.io/sorana/transport"
)

// Controller events. Each producer posts at most one per input.
type (
	// speechStarted is voice onset while the assistant is silent, or the
	// final-interruption threshold while it speaks.
	speechStarted struct{}
	// backchannel is speech during playback that stopped below the
	// final-interruption threshold.
	backchannel struct{}
	// overlapStarted is the onset of speech during playback; the listener
	// has ducked playback.
	overlapStarted struct{}
	// falseInterruption is the end of the false-interruption window.
	falseInterruption struct{ token uint64 }
	// synthesized is one chunk of a Response's audio, posted before the
	// chunk reaches the speaker.
	synthesized struct {
		response string
		gen      uint64
		segment  int
		samples  int
		words    []provider.WordMark
		final    bool
	}
	vadStopped struct {
		score   float32
		scored  bool // false when the turn detector did not run
		segment int
	}
	transcribed       struct{ provider.Transcript }
	hesitationExpired struct{ token uint64 }
	holdExpired       struct{ token uint64 }
	agentMessage      struct{ *soranav1.AgentMessage }
	playback          struct {
		kind     playbackKind
		response string
		gen      uint64
		samples  int // published under gen so far
		dropped  int // stale frames dropped since the previous report
	}
	synthesisFailed struct {
		response string
		gen      uint64
		err      error
	}
)

type playbackKind uint8

const (
	playbackNone playbackKind = iota
	playbackStarted
	playbackProgress
	playbackFinished
	// playbackPaused: the speaker paused gen at samples.
	playbackPaused
	// playbackFlushed: gen was flushed after samples were published.
	playbackFlushed
)

// turn is the open Turn, or the last committed one while it may reopen.
type turn struct {
	id        string
	startedAt time.Time
	speaking  bool
	// endpointed is set once the Turn is decided complete; it commits when
	// every segment's transcript has arrived and no hold is active.
	endpointed bool
	segments   []segment // in segment order
	revision   uint64    // last committed Transcript revision
	// reopened Turns use hesitation timing only, and never reopen again.
	reopened bool
	spec     turnSpec
}

type segment struct {
	n    int
	text string
	done bool
	err  error // the transcription failed, wholly or in part
	// audio is how much of the segment was sent for transcription.
	audio time.Duration
	// score is the turn detector's score of the segment's VAD stop, if
	// scored.
	score  float32
	scored bool
}

// response is a Response that has not reached a terminal state, or one
// waiting for the speaker's final position for its Delivery report.
type response struct {
	id       string
	turnID   string
	priority soranav1.ResponsePriority // never unspecified
	state    soranav1.ResponseStateKind
	runes    uint64          // code points received
	text     strings.Builder // the original text received
	done     bool            // all text received

	// seg cuts the text into Segments; segs are those cut so far, the
	// first written of them already submitted to the TTS.
	seg     *text.Segmenter
	segs    []spoken
	written int
	// final: the TTS delivered the Response's last chunk.
	final bool
	// published is the last reported count of samples published.
	published int
	// started: some of its audio was published.
	started bool
	// overlap: paused by speech during playback, in the
	// false-interruption window. agentPaused: paused by playback.pause.
	overlap     bool
	agentPaused bool
	// suspended: paused while the Session is suspended.
	suspended bool

	ttlTimer   clock.Timer
	pauseTimer clock.Timer // the pause cap while agentPaused
	pauseToken uint64

	interruptedBy string // Turn that interrupted it

	// draftRev is the Draft revision the Response answers; held: it waits
	// unplayable for the Draft's confirmation, and ttl starts then.
	draftRev uint64
	held     bool
	ttl      time.Duration
	// pre is the pre-synthesis of its first Segment while held. base is
	// how many Segments were synthesised before its synthesis opened.
	pre  *presynth
	base int

	gen    uint64
	stream provider.SynthesisStream
	cancel context.CancelFunc
}

// spoken is one Segment of a Response and the audio synthesised for it.
type spoken struct {
	start, end int    // original code-point range
	text       string // normalised text sent to the TTS
	exprs      []expression.Placement
	samples    int  // audio received
	done       bool // all its audio received
	words      []provider.WordMark
	// silent: the whole text is unspeakable; nothing is written.
	silent bool
}

// controller owns the Session's conversation state. Only its goroutine
// touches the fields below; state is in ordered slices, never iterated
// maps.
type controller struct {
	ctx         context.Context
	in          *inbox.Inbox[any]
	clk         clock.Clock
	t0          time.Time
	id          string
	participant string
	tt          TurnTaking
	detector    bool // a turn detector is configured
	tts         provider.Synthesizer
	agent       func(*soranav1.EngineMessage)
	trace       func(string)
	tel         *telemetry.Session
	lis         *listener
	spk         *speaker

	seq       uint64
	turns     int
	turn      *turn
	committed string // ID of the last committed Turn
	// last is the last committed Turn while it may reopen: it has not
	// reopened before and no audio has been published since its commit.
	last *turn

	language    string
	smartTurn   bool // language is allow-listed for the turn detector
	languageSet bool // set by the Agent; detection no longer applies
	// hint passes the language to providers once it is explicit: set at
	// start, by the Agent, or detected.
	hint     *provider.LanguageHint
	detected bool // the first segment's transcript arrived

	// Listener state last commanded.
	scoring   bool
	assistant bool

	backchannels int

	hesToken uint64
	hesTimer clock.Timer

	held      bool
	holdToken uint64
	holdTimer clock.Timer

	gen       uint64
	responses []*response // pending and active, in arrival order
	active    *response

	pb  Playback
	rtt transport.RTTReporter // nil: the round trip counts as zero
	// overlapping: speech during playback is in progress; confirming:
	// the listener was told its word count made the interruption final.
	overlapping bool
	confirming  bool
	fiToken     uint64
	fiTimer     clock.Timer
	// flushing holds ended Responses waiting for the speaker's final
	// position, for their Delivery reports.
	flushing []*response
	ledger   ledger
	// exprDropped counts Expressions dropped in this Session.
	exprDropped int

	// stop ends the Session.
	stop  func()
	sched Scheduling
	// spoke: the user has spoken; lastSpoke is their last voiced frame.
	spoke      bool
	lastSpoke  time.Time
	floorTimer clock.Timer
	floorToken uint64
	floorDue   time.Time

	// participants are the distinct remote participant identities, in
	// arrival order. suspended: more than one is in the call.
	participants []string
	suspended    bool
	mpToken      uint64
	mpTimer      clock.Timer

	// listeningOnly: the TTS is exhausted. asrDown: the ASR is exhausted
	// and the Session suspended until it ends.
	listeningOnly bool
	asrDown       bool
	asrToken      uint64
	asrTimer      clock.Timer

	// The Reaction lane: cues waiting in order, and the one sounding.
	rx              Reactions
	lane            []*cue
	sounding        *cue
	reacted         bool // a Reaction played; lastReaction is when
	lastReaction    time.Time
	policy          []string // autonomous backchannel kinds; none: off
	policyIntensity float32
	bcToken         uint64
	bcTimer         clock.Timer

	// Acoustic analysis: prosody and emotion are enabled; observing holds
	// committed revisions awaiting their acoustic.observation.
	prosody   bool
	emotion   bool
	observing []*observation

	// grace tracks the Agent's connection and the Grace window.
	grace grace

	// usage accounts the Session's usage; nil once it ended, or without
	// accounting. usageTimer re-arms the periodic usage.summary.
	usage      *usage.Account
	usageToken uint64
	usageTimer clock.Timer

	// spec is the Session's speculation: Drafts and shadow metrics.
	spec speculation
}

func newController(ctx context.Context, cfg Config, lis *listener, spk *speaker) *controller {
	c := &controller{
		ctx:         ctx,
		in:          inbox.New[any](cfg.Counter),
		clk:         cfg.Clock,
		t0:          cfg.Clock.Now(),
		id:          cfg.ID,
		participant: cfg.Participant,
		tt:          cfg.TurnTaking.withDefaults(),
		detector:    cfg.Turn != nil,
		tts:         cfg.TTS,
		agent:       cfg.Agent,
		trace:       cfg.Trace,
		tel:         cfg.Telemetry,
		lis:         lis,
		spk:         spk,
		pb:          cfg.Playback.withDefaults(),
		sched:       cfg.Scheduling.withDefaults(),
		rx:          cfg.Reactions.withDefaults(),
		prosody:     cfg.Prosody,
		emotion:     cfg.Emotion != nil,
		usage:       cfg.Usage,
		spec:        newSpeculation(cfg),
	}
	if cfg.Participant != "" {
		c.participants = []string{cfg.Participant}
	}
	c.rtt, _ = cfg.Transport.(transport.RTTReporter)
	c.hint = provider.LanguageHintOf(ctx)
	c.hint.Set(cfg.Language)
	lang := cfg.Language
	if lang == "" {
		lang = c.tt.Language
	}
	c.setLanguage(lang)
	// The listener has not started: set its initial state directly.
	c.scoring = c.wantScoring()
	lis.scoring = c.scoring
	return c
}

func (c *controller) tracef(format string, args ...any) {
	if c.trace == nil {
		return
	}
	c.trace(fmt.Sprintf("%6dms ", c.clk.Now().Sub(c.t0).Milliseconds()) + fmt.Sprintf(format, args...))
}

func (c *controller) handle(e any) {
	switch e := e.(type) {
	case speechStarted:
		c.onSpeechStarted()
	case backchannel:
		c.backchannels++
		c.overlapping, c.confirming = false, false
		c.userSpoke()
		c.tracef("user backchannel during playback (%d so far)", c.backchannels)
	case overlapStarted:
		c.onOverlap()
	case falseInterruption:
		c.onFalseInterruption(e.token)
	case synthesized:
		c.onSynthesized(e)
	case vadStopped:
		c.onVADStopped(e)
	case transcribed:
		c.onTranscribed(e.Transcript)
	case hesitationExpired:
		c.onHesitationExpired(e.token)
	case holdExpired:
		if e.token == c.holdToken && c.held {
			c.holdTimer = nil
			c.release("cap reached")
		}
	case agentMessage:
		if c.grace.bye {
			c.tracef("agent message after the session ended ignored")
			break
		}
		c.onAgentMessage(e.AgentMessage)
	case agentEvent:
		c.onAgentEvent(e)
	case reconnectNoticeDue:
		c.onReconnectNoticeDue(e.token)
	case graceExpired:
		c.onGraceExpired(e.token)
	case *playback:
		c.onPlayback(*e)
		c.spk.recycle(e)
	case synthesisFailed:
		if r := c.active; r != nil && r.id == e.response && r.gen == e.gen {
			c.failSynthesis(r, e.err)
		}
	case asrExpired:
		c.onASRExpired(e.token)
	case floorFree:
		c.onFloorFree(e.token)
	case ttlExpired:
		c.onTTLExpired(e.r)
	case pauseCapped:
		c.onPauseCapped(e)
	case participantEvent:
		c.onParticipant(e)
	case multipartyExpired:
		c.onMultipartyExpired(e.token)
	case noticeRequest:
		c.onNotice(e)
	case reactionExpired:
		c.onReactionExpired(e.q)
	case backchannelDue:
		c.onBackchannelDue(e.token)
	case observed:
		c.onObserved(e.obs)
	case emotionResult:
		c.onEmotion(e)
	case callEnded:
		c.onCallEnded(e.reason)
	case shuttingDown:
		c.onShutdown()
	case goodbyeCapped:
		c.onGoodbyeCapped()
	case usageDue:
		c.onUsageDue(e.token)
	case presynthesized:
		c.onPresynthesized(e)
	default:
		panic(fmt.Sprintf("session: unknown controller event %T", e))
	}
	c.syncListener()
	c.endAfterGoodbye()
}

// syncListener commands the listener when the state it depends on changed:
// whether the assistant is publishing, and whether VAD stops are scored.
func (c *controller) syncListener() {
	if a := c.active != nil && (c.active.state == soranav1.ResponseStateKind_RESPONSE_STATE_KIND_SPEAKING || c.active.overlap); a != c.assistant {
		c.assistant = a
		c.lis.in.Post(inbox.Normal, listenerEvent{cmd: cmdAssistant, arg: b2i(a)})
	}
	if s := c.wantScoring(); s != c.scoring {
		c.scoring = s
		c.lis.in.Post(inbox.Normal, listenerEvent{cmd: cmdScoring, arg: b2i(s)})
	}
}

// wantScoring reports whether the next VAD stop should run the turn
// detector.
func (c *controller) wantScoring() bool {
	return c.detector && c.smartTurn && (c.turn == nil || !c.turn.reopened)
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// shutdown ends every open Response with reason hangup once the loop has
// stopped, or when the controller ends the Session, and releases provider
// work. Delivery reports use the last position the speaker reported. A
// second call does nothing.
func (c *controller) shutdown() {
	for _, r := range append([]*response(nil), c.responses...) {
		c.end(r, soranav1.ResponseStateKind_RESPONSE_STATE_KIND_CANCELLED,
			soranav1.ResponseEndReason_RESPONSE_END_REASON_HANGUP)
	}
	for _, r := range c.flushing {
		c.report(r)
	}
	c.flushing = nil
	c.stopHesitation()
	c.stopFalseInterruption()
	c.stopGrace()
	for _, t := range []clock.Timer{c.holdTimer, c.floorTimer, c.mpTimer, c.asrTimer} {
		if t != nil {
			t.Stop()
		}
	}
	if q := c.sounding; q != nil {
		closeDone(q.done)
		c.sounding = nil
	}
	for _, q := range c.lane {
		if q.timer != nil {
			q.timer.Stop()
		}
		closeDone(q.done)
	}
	c.lane = nil
	c.endUsage()
	c.tel.Close()
}

// onSpeechStarted opens, resumes or reopens a Turn. The listener posts it
// at voice onset while the assistant is silent, and once speech outlasts
// the final-interruption threshold while it speaks; either way the Turn
// takes the Floor from any active Response.
func (c *controller) onSpeechStarted() {
	if t := c.turn; t != nil {
		if c.stopHesitation() {
			c.tracef("turn %s resumed, hesitation hold cancelled", t.id)
		}
		t.speaking, t.endpointed = true, false
		return
	}
	if t := c.last; t != nil {
		c.reopen(t)
	} else {
		c.turns++
		c.turn = &turn{id: fmt.Sprintf("t%d", c.turns), startedAt: c.clk.Now()}
		c.tracef("turn %s started", c.turn.id)
		c.tel.TurnStarted(c.turn.id, c.overlapping)
		c.emit(&soranav1.EngineMessage{Payload: &soranav1.EngineMessage_TurnStarted{TurnStarted: &soranav1.TurnStarted{
			TurnId:              c.turn.id,
			ParticipantIdentity: c.participant,
		}}})
	}
	c.turn.speaking = true
	c.overlapping, c.confirming = false, false
	c.stopFalseInterruption()
	if r := c.active; r != nil {
		// Final interruption: the Generation is swapped and flushed.
		r.interruptedBy = c.turn.id
		c.end(r, soranav1.ResponseStateKind_RESPONSE_STATE_KIND_INTERRUPTED,
			soranav1.ResponseEndReason_RESPONSE_END_REASON_INTERRUPTED)
	}
}

// reopen continues t, the last committed Turn, under a later revision. Its
// Responses have published nothing; they end as superseded.
func (c *controller) reopen(t *turn) {
	c.last = nil
	c.committed = ""
	c.turn = t
	t.reopened, t.endpointed = true, false
	c.tracef("turn %s reopened", t.id)
	c.tel.TurnReopened(t.id)
	c.emit(&soranav1.EngineMessage{Payload: &soranav1.EngineMessage_TurnReopened{TurnReopened: &soranav1.TurnReopened{
		TurnId:   t.id,
		Revision: t.revision,
	}}})
	c.unobserve(t)
	c.lis.in.Post(inbox.Normal, listenerEvent{cmd: cmdReopen})
	for _, r := range append([]*response(nil), c.responses...) {
		switch {
		case r.turnID == t.id && r.draftRev != 0:
			// A reopen withdraws the confirmed Draft.
			c.end(r, soranav1.ResponseStateKind_RESPONSE_STATE_KIND_CANCELLED,
				soranav1.ResponseEndReason_RESPONSE_END_REASON_DRAFT_MISMATCH)
		case r.turnID == t.id && r.priority != soranav1.ResponsePriority_RESPONSE_PRIORITY_BACKGROUND:
			c.end(r, soranav1.ResponseStateKind_RESPONSE_STATE_KIND_EXPIRED,
				soranav1.ResponseEndReason_RESPONSE_END_REASON_SUPERSEDED)
		}
	}
}

// onVADStopped applies the commit rule: a turn-detector score above the
// threshold commits at the VAD stop, otherwise the Turn waits for the
// hesitation timeout or the provider hint.
func (c *controller) onVADStopped(e vadStopped) {
	t := c.turn
	if t == nil {
		c.tracef("vad stop without a turn ignored")
		return
	}
	t.speaking = false
	t.segments = append(t.segments, segment{n: e.segment, score: e.score, scored: e.scored})
	c.tel.VADStopped(t.id, e.segment, e.scored, c.tt.VADStop)
	c.userSpoke()
	c.playCue() // a requested Reaction waits for a user pause
	switch {
	case t.reopened:
		c.tracef("turn %s vad stop, reopened: hesitation hold", t.id)
	case !c.detector:
		c.tracef("turn %s vad stop, no turn detector: hesitation hold", t.id)
	case !c.smartTurn:
		c.tracef("turn %s vad stop, language %s not allow-listed: hesitation hold", t.id, c.language)
	case !e.scored:
		c.tracef("turn %s vad stop, no end-of-turn score: hesitation hold", t.id)
	case e.score > c.tt.EndOfTurn:
		c.tracef("turn %s vad stop, end of turn %.2f: endpointed", t.id, e.score)
		c.endpoint(t)
		return
	default:
		c.tracef("turn %s vad stop, end of turn %.2f: hesitation hold", t.id, e.score)
		c.armBackchannel()
	}
	c.hesToken++
	tok := c.hesToken
	c.hesTimer = c.clk.AfterFunc(c.tt.Hesitation-c.tt.VADStop, func() {
		c.in.Post(inbox.Normal, hesitationExpired{tok})
	})
}

// stopHesitation cancels a pending hesitation hold. Bumping the token makes
// an already-posted expiry stale.
func (c *controller) stopHesitation() bool {
	c.stopBackchannel()
	if c.hesTimer == nil {
		return false
	}
	c.hesToken++
	c.hesTimer.Stop()
	c.hesTimer = nil
	return true
}

func (c *controller) onHesitationExpired(token uint64) {
	if token != c.hesToken || c.turn == nil || c.turn.speaking {
		return // stale: speech resumed after the timer fired
	}
	c.hesTimer = nil
	c.tracef("turn %s hesitation timeout: endpointed", c.turn.id)
	c.endpoint(c.turn)
}

func (c *controller) onTranscribed(tr provider.Transcript) {
	if tr.Partial {
		c.tel.Partial()
		c.onPartial(countWords([]rune(tr.Text)))
		return
	}
	t := c.turn
	if t == nil || !slices.ContainsFunc(t.segments, func(s segment) bool { return s.n == tr.Segment }) {
		// No Turn claims the transcript.
		if tr.Err == nil {
			c.usage.Discarded(perr.ASR, tr.Audio)
		}
		return
	}
	for i := range t.segments {
		s := &t.segments[i]
		if s.n != tr.Segment {
			continue
		}
		s.done, s.text, s.err, s.audio = true, tr.Text, tr.Err, tr.Audio
		c.tel.Transcribed(t.id, s.n, tr.Err != nil)
		if tr.Err != nil {
			c.tracef("turn %s segment %d transcription failed", t.id, s.n)
			if perr.Exhausting(tr.Err) {
				c.asrExhausted(tr.Err)
				return
			}
		} else {
			c.tracef("turn %s segment %d transcribed (%d code points)", t.id, s.n, utf8.RuneCountInString(tr.Text))
			c.detectLanguage(tr.Language)
			c.draftSegment(t, i)
		}
		// The hint only counts for the latest segment while the user is
		// silent, so it never commits before the VAD stop. A reopened Turn
		// uses hesitation timing only.
		if tr.Endpoint && !t.endpointed {
			if i == len(t.segments)-1 && !t.speaking && !t.reopened {
				c.tracef("turn %s provider endpoint hint: endpointed", t.id)
				c.endpoint(t)
				return
			}
			c.tracef("turn %s provider endpoint hint ignored", t.id)
		}
		c.tryCommit(t)
		c.speculate(t, i)
		return
	}
}

// detectLanguage applies the provider's detected language from the
// Session's first transcribed segment, unless the Agent set one.
func (c *controller) detectLanguage(lang string) {
	if c.detected {
		return
	}
	c.detected = true
	if lang == "" || c.languageSet {
		return
	}
	c.hint.Set(lang)
	if lang == c.language {
		return
	}
	c.setLanguage(lang)
	c.tracef("language %s detected, turn detector %s", c.language, onOff(c.smartTurn))
}

func (c *controller) setLanguage(lang string) {
	c.language = lang
	c.smartTurn = c.tt.smartTurnLanguage(lang)
}

func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

// endpoint decides t is complete; it commits once all its transcripts are
// in.
func (c *controller) endpoint(t *turn) {
	c.stopHesitation()
	t.endpointed = true
	c.tryCommit(t)
}

func (c *controller) tryCommit(t *turn) {
	if !t.endpointed || t.speaking {
		return
	}
	parts := make([]string, 0, len(t.segments))
	var failed error // the last segment failure
	for _, s := range t.segments {
		if !s.done {
			return
		}
		if s.err != nil {
			failed = s.err
		}
		if s.text != "" {
			parts = append(parts, s.text)
		}
	}
	if c.held {
		c.tracef("turn %s commit deferred by hold", t.id)
		return
	}
	if failed != nil && len(parts) == 0 {
		c.dropUntranscribed(t, failed)
		return
	}
	c.turn = nil
	c.committed = t.id
	t.revision++
	if !t.reopened {
		c.last = t
	}
	c.lis.in.Post(inbox.Normal, listenerEvent{cmd: cmdTurnEnded, arg: t.segments[len(t.segments)-1].n})
	if failed != nil {
		c.tracef("turn %s committed with a gap", t.id)
		c.providerError(perr.ASR, failed, t.id, false)
	} else {
		c.tracef("turn %s committed", t.id)
	}
	c.tel.Committed(t.id)
	text := strings.Join(parts, " ")
	confirmed := c.settleDrafts(t, text, failed != nil)
	c.emit(&soranav1.EngineMessage{Payload: &soranav1.EngineMessage_TurnTranscript{TurnTranscript: &soranav1.TurnTranscript{
		TurnId:                 t.id,
		Revision:               t.revision,
		Text:                   text,
		Committed:              true,
		ParticipantIdentity:    c.participant,
		Gap:                    failed != nil,
		ConfirmedDraftRevision: confirmed,
	}}})
	c.observe(t)
	// Responses tied to an earlier Turn that never started are superseded;
	// background ones live until their TTL.
	for _, r := range append([]*response(nil), c.responses...) {
		if r != c.active && r.turnID != "" && r.turnID != t.id &&
			r.priority != soranav1.ResponsePriority_RESPONSE_PRIORITY_BACKGROUND {
			c.end(r, soranav1.ResponseStateKind_RESPONSE_STATE_KIND_EXPIRED,
				soranav1.ResponseEndReason_RESPONSE_END_REASON_SUPERSEDED)
		}
	}
	c.startNext()
}

func (c *controller) onAgentMessage(m *soranav1.AgentMessage) {
	switch p := m.GetPayload().(type) {
	case *soranav1.AgentMessage_ResponseStart:
		c.onResponseStart(p.ResponseStart)
	case *soranav1.AgentMessage_ResponseDelta:
		c.onResponseDelta(p.ResponseDelta)
	case *soranav1.AgentMessage_ResponseDone:
		c.onResponseDone(p.ResponseDone)
	case *soranav1.AgentMessage_ResponseCancel:
		c.onResponseCancel(p.ResponseCancel.GetResponseId())
	case *soranav1.AgentMessage_PlaybackPause:
		c.onPlaybackPause(p.PlaybackPause.GetResponseId())
	case *soranav1.AgentMessage_PlaybackResume:
		c.onPlaybackResume(p.PlaybackResume.GetResponseId())
	case *soranav1.AgentMessage_PlaybackStop:
		c.onPlaybackStop(p.PlaybackStop.GetResponseId())
	case *soranav1.AgentMessage_TurnHold:
		c.onHold()
	case *soranav1.AgentMessage_TurnRelease:
		if !c.held {
			c.tracef("turn.release without a hold ignored")
			return
		}
		c.release("released")
	case *soranav1.AgentMessage_SessionSetLanguage:
		lang := p.SessionSetLanguage.GetLanguage()
		if lang == "" {
			c.tracef("session.set_language without a language ignored")
			return
		}
		c.languageSet = true
		c.hint.Set(lang)
		c.setLanguage(lang)
		c.tracef("language set to %s, turn detector %s", c.language, onOff(c.smartTurn))
	case *soranav1.AgentMessage_ReactionRequest:
		c.onReactionRequest(p.ReactionRequest)
	case *soranav1.AgentMessage_ReactionPolicy:
		c.onReactionPolicy(p.ReactionPolicy)
	case *soranav1.AgentMessage_UsageReport:
		c.onUsageReport(p.UsageReport)
	case *soranav1.AgentMessage_SessionHangup:
		// The Agent's own decision: no goodbye notice, the call ends now.
		c.onCallEnded(soranav1.SessionStateReason_SESSION_STATE_REASON_AGENT_HANGUP)
	default:
		c.tracef("agent message %T ignored", p)
	}
}

// onHold starts a turn.hold: no Turn commits until it is released or
// reaches its cap. User speech does not end it.
func (c *controller) onHold() {
	if c.held {
		c.tracef("turn.hold during a hold ignored")
		return
	}
	c.held = true
	c.holdToken++
	tok := c.holdToken
	c.holdTimer = c.clk.AfterFunc(c.tt.HoldCap, func() {
		c.in.Post(inbox.Normal, holdExpired{tok})
	})
	c.tracef("turn hold started")
}

// release ends the hold; a Turn already judged complete commits now.
func (c *controller) release(why string) {
	c.held = false
	if c.holdTimer != nil {
		c.holdToken++
		c.holdTimer.Stop()
		c.holdTimer = nil
	}
	c.tracef("turn hold ended: %s", why)
	if c.turn != nil {
		c.tryCommit(c.turn)
	}
}

func (c *controller) onResponseStart(m *soranav1.ResponseStart) {
	id := m.GetResponseId()
	if id == "" || c.response(id) != nil {
		c.tracef("response.start with missing or duplicate id ignored")
		return
	}
	if c.pendingCount() >= c.sched.MaxPending {
		c.rejectPending(id)
		return
	}
	r := &response{
		id: id, turnID: m.GetTurnId(), priority: m.GetPriority(),
		state: soranav1.ResponseStateKind_RESPONSE_STATE_KIND_PENDING,
		seg:   text.NewSegmenter(text.Options{Language: c.language}),
	}
	if r.priority == soranav1.ResponsePriority_RESPONSE_PRIORITY_UNSPECIFIED {
		r.priority = soranav1.ResponsePriority_RESPONSE_PRIORITY_NORMAL
	}
	c.responses = append(c.responses, r)
	c.tel.ResponseStarted(r.id, r.turnID, m.GetFiller())
	if r.priority == soranav1.ResponsePriority_RESPONSE_PRIORITY_NORMAL {
		c.tracef("response %s started by agent for turn %q", r.id, r.turnID)
	} else {
		c.tracef("response %s started by agent for turn %q, %s", r.id, r.turnID, priorityName(r.priority))
	}
	c.emitState(r, soranav1.ResponseEndReason_RESPONSE_END_REASON_UNSPECIFIED)
	if c.listeningOnly {
		c.tracef("response %s cannot be spoken: listening-only", r.id)
		c.end(r, soranav1.ResponseStateKind_RESPONSE_STATE_KIND_CANCELLED,
			soranav1.ResponseEndReason_RESPONSE_END_REASON_FAILED)
		return
	}
	if c.holdDraft(r, m) {
		return
	}
	if r.turnID != "" && r.turnID != c.committed && r.priority != soranav1.ResponsePriority_RESPONSE_PRIORITY_BACKGROUND {
		c.end(r, soranav1.ResponseStateKind_RESPONSE_STATE_KIND_EXPIRED,
			soranav1.ResponseEndReason_RESPONSE_END_REASON_SUPERSEDED)
		return
	}
	if ttl := m.GetTtlMs(); ttl > 0 {
		c.armTTL(r, time.Duration(min(ttl, maxTTLms))*time.Millisecond)
	}
	c.startNext()
}

func priorityName(p soranav1.ResponsePriority) string {
	return strings.ToLower(strings.TrimPrefix(p.String(), "RESPONSE_PRIORITY_"))
}

func (c *controller) onResponseDelta(m *soranav1.ResponseDelta) {
	r := c.response(m.GetResponseId())
	if r == nil || r.done {
		c.tracef("response.delta for unknown or done response ignored")
		return
	}
	delta, off := m.GetText(), m.GetOffset()
	n := uint64(utf8.RuneCountInString(delta))
	switch {
	case off > r.runes:
		c.tracef("response %s delta gap at %d (have %d) ignored", r.id, off, r.runes)
		return
	case off+n <= r.runes:
		return // already received
	case off+n-r.synthesised() > uint64(c.sched.MaxText):
		c.rejectText(r)
		return
	}
	// Skip the code points already received.
	for skip := r.runes - off; skip > 0; skip-- {
		_, size := utf8.DecodeRuneInString(delta)
		delta = delta[size:]
	}
	r.runes = off + n
	r.text.WriteString(delta)
	c.tel.Delta(r.id)
	exprs := c.expressions(r, m.GetExpressions())
	c.tracef("response %s delta to %d code points", r.id, r.runes)
	c.submit(r, r.seg.Write(delta, exprs...))
}

// expressions converts a delta's Expressions, dropping those of no known
// kind.
func (c *controller) expressions(r *response, in []*soranav1.Expression) []expression.Expression {
	if len(in) == 0 {
		return nil
	}
	out := make([]expression.Expression, 0, len(in))
	for _, e := range in {
		k := e.GetKind()
		if k <= soranav1.ExpressionKind_EXPRESSION_KIND_UNSPECIFIED || k > soranav1.ExpressionKind_EXPRESSION_KIND_PAUSE {
			c.dropExpressions(r, 1)
			continue
		}
		out = append(out, expression.Expression{
			Kind:   expression.Kind(k),
			Value:  e.GetValue(),
			Offset: int(min(e.GetOffset(), uint64(maxOffset))),
		})
	}
	return out
}

// maxOffset bounds Expression offsets converted to int.
const maxOffset = 1 << 31

func (c *controller) dropExpressions(r *response, n int) {
	if n == 0 {
		return
	}
	c.exprDropped += n
	c.tracef("response %s expressions dropped: %d (%d this session)", r.id, n, c.exprDropped)
}

// submit queues r's newly cut Segments and writes them to the TTS if its
// synthesis is open. A trailing Segment with nothing to speak joins the
// previous one, so every written Segment has audio.
func (c *controller) submit(r *response, segs []text.Segment) {
	for _, s := range segs {
		if s.Text == "" && len(s.Expressions) == 0 && len(r.segs) > 0 {
			r.segs[len(r.segs)-1].end = s.End
			continue
		}
		sp := spoken{start: s.Start, end: s.End, text: s.Text, exprs: s.Expressions}
		if s.Text == "" && len(s.Expressions) == 0 {
			sp.silent, sp.done = true, true
		}
		r.segs = append(r.segs, sp)
	}
	c.write(r)
	c.presynthesize(r)
}

// write submits r's queued Segments to its open synthesis.
func (c *controller) write(r *response) {
	if r.stream == nil {
		return
	}
	for ; r.written < len(r.segs); r.written++ {
		s := &r.segs[r.written]
		if s.silent {
			continue
		}
		dropped, err := r.stream.Write(s.text, s.exprs)
		s.exprs = nil
		if err != nil {
			c.failSynthesis(r, err)
			return
		}
		c.tel.Submitted(r.id)
		c.dropExpressions(r, dropped)
	}
}

func (c *controller) onResponseCancel(id string) {
	r := c.response(id)
	if r == nil {
		c.tracef("response.cancel for unknown response ignored")
		return
	}
	c.tracef("response %s cancelled by agent", r.id)
	c.end(r, soranav1.ResponseStateKind_RESPONSE_STATE_KIND_CANCELLED,
		soranav1.ResponseEndReason_RESPONSE_END_REASON_AGENT_CANCEL)
}

func (c *controller) onResponseDone(m *soranav1.ResponseDone) {
	r := c.response(m.GetResponseId())
	if r == nil || r.done {
		return
	}
	r.done = true
	c.tracef("response %s text done", r.id)
	c.submit(r, r.seg.Close())
	if c.response(r.id) == r && r.stream != nil {
		if err := r.stream.Close(); err != nil {
			c.failSynthesis(r, err)
		}
	}
}

// start opens synthesis for r under a new Generation.
func (c *controller) start(r *response) {
	c.gen++
	r.gen = c.gen
	c.active = r
	c.spk.activeGen.Store(r.gen)
	ctx, cancel := context.WithCancel(c.ctx)
	r.cancel = cancel
	if c.usePresynth(r) {
		return
	}
	id, gen, base := r.id, r.gen, r.base
	stream, err := c.tts.Open(ctx, func(s provider.Synthesis) {
		if s.Err != nil {
			c.in.Post(inbox.Normal, synthesisFailed{response: id, gen: gen, err: s.Err})
			return
		}
		// The ledger learns of the audio before the speaker can publish
		// it.
		c.in.Post(inbox.Normal, synthesized{
			response: id, gen: gen, segment: s.Segment + base, samples: len(s.PCM), words: s.Words, final: s.Final,
		})
		c.spk.in.Post(inbox.Normal, speakerEvent{cmd: spkChunk, chunk: chunk{response: id, gen: gen, pcm: s.PCM, final: s.Final}})
	})
	if err != nil {
		c.failSynthesis(r, err)
		return
	}
	r.stream = stream
	c.tracef("response %s synthesis opened, generation %d", r.id, r.gen)
	c.write(r)
	if c.response(r.id) != r || !r.done {
		return
	}
	if err := stream.Close(); err != nil {
		c.failSynthesis(r, err)
	}
}

// onSynthesized records a chunk of the active Response's audio against
// its Segment.
func (c *controller) onSynthesized(e synthesized) {
	c.usage.Synthesized(samplesDuration(e.samples))
	r := c.active
	if r == nil || r.id != e.response || r.gen != e.gen {
		// Its Response ended: the audio is never published.
		c.usage.Discarded(perr.TTS, samplesDuration(e.samples))
		return
	}
	c.tel.Synthesized(r.id, e.final)
	// Map the Write index to the Segment; an unspeakable Segment was
	// never written.
	k, w := -1, -1
	for i := range r.segs {
		if r.segs[i].silent {
			continue
		}
		if w++; w == e.segment {
			k = i
			break
		}
	}
	for i := 0; i < len(r.segs) && (i < k || e.final); i++ {
		r.segs[i].done = true
	}
	if k >= 0 {
		s := &r.segs[k]
		s.words = append(s.words, e.words...)
		s.samples += e.samples
	}
	if e.final {
		r.final = true
	}
}

func (c *controller) onPlayback(e playback) {
	if e.dropped > 0 {
		c.tracef("speaker dropped %d stale frames", e.dropped)
		c.tel.FramesDropped(e.dropped)
	}
	if c.cueFinished(e) {
		return
	}
	if e.kind == playbackFlushed {
		c.onFlushed(e)
		return
	}
	r := c.active
	if r == nil || r.gen != e.gen {
		return
	}
	r.published = e.samples
	if e.kind == playbackPaused {
		c.tracef("response %s paused at %d samples", r.id, e.samples)
		c.tel.Silence()
		return
	}
	if !r.started {
		r.started = true
		r.state = soranav1.ResponseStateKind_RESPONSE_STATE_KIND_SPEAKING
		c.last = nil // audio published: further speech is a new Turn
		c.tel.Published(r.id, c.playoutDelay())
		c.emitState(r, soranav1.ResponseEndReason_RESPONSE_END_REASON_UNSPECIFIED)
	}
	if c.trace != nil {
		// Checked here, not only in tracef: boxing the arguments would
		// allocate on every position report.
		c.tracef("response %s published %d samples", r.id, e.samples)
	}
	if e.kind == playbackFinished {
		c.end(r, soranav1.ResponseStateKind_RESPONSE_STATE_KIND_COMPLETED,
			soranav1.ResponseEndReason_RESPONSE_END_REASON_UNSPECIFIED)
	}
}

// end moves r to a terminal state and releases its synthesis. If r was
// active and did not complete, the Generation is swapped and the speaker
// flushed, so none of its audio plays afterwards; once any of its audio
// was published, a Delivery report follows when the speaker reports its
// final position.
func (c *controller) end(r *response, state soranav1.ResponseStateKind, reason soranav1.ResponseEndReason) {
	if r.cancel != nil {
		r.cancel()
	}
	if r.ttlTimer != nil {
		r.ttlTimer.Stop()
		r.ttlTimer = nil
	}
	c.stopPauseCap(r)
	c.dropPresynth(r)
	completed := state == soranav1.ResponseStateKind_RESPONSE_STATE_KIND_COMPLETED
	if !completed && r.stream != nil && !r.final {
		c.usage.Cancelled(perr.TTS)
	}
	if !completed && (r != c.active || !r.started) {
		// No Delivery report follows: none of its audio plays.
		c.discardUnpublished(r)
	}
	if r == c.active {
		c.active = nil
		c.spk.duck.Store(false)
		c.stopFalseInterruption()
		if !completed {
			c.tel.CancelRequested(r.id)
			c.gen++
			c.spk.activeGen.Store(c.gen)
			if r.started {
				c.flushing = append(c.flushing, r)
			}
			if c.ctx.Err() == nil {
				c.spk.in.Post(inbox.Normal, speakerEvent{cmd: spkFlush, gen: r.gen})
			}
		}
	}
	if completed {
		c.ledger.add(c.estimate(r, true))
	}
	for i, x := range c.responses {
		if x == r {
			c.responses = append(c.responses[:i], c.responses[i+1:]...)
			break
		}
	}
	r.state = state
	c.tracef("response %s %s", r.id, stateName(state))
	c.tel.ResponseEnded(r.id, state, reason)
	c.emitState(r, reason)
	// In listening-only mode, or with the ASR exhausted, the sorry notice
	// plays once, when the Session's state changes.
	if reason == soranav1.ResponseEndReason_RESPONSE_END_REASON_FAILED && c.rx.Sorry && c.ctx.Err() == nil &&
		!c.listeningOnly && !c.asrDown {
		c.onNotice(noticeRequest{kind: noticeSorry})
	}
	c.startNext()
}

func (c *controller) response(id string) *response {
	for _, r := range c.responses {
		if r.id == id {
			return r
		}
	}
	return nil
}

func (c *controller) emitState(r *response, reason soranav1.ResponseEndReason) {
	c.emit(&soranav1.EngineMessage{Payload: &soranav1.EngineMessage_ResponseState{ResponseState: &soranav1.ResponseState{
		ResponseId:         r.id,
		State:              r.state,
		Reason:             reason,
		InterruptingTurnId: r.interruptedBy,
	}}})
}

// emit stamps m with the Session ID and the next seq and hands it to the
// Agent.
func (c *controller) emit(m *soranav1.EngineMessage) {
	c.seq++
	m.SessionId, m.Seq = c.id, c.seq
	c.agent(m)
}

func stateName(s soranav1.ResponseStateKind) string {
	return strings.ToLower(strings.TrimPrefix(s.String(), "RESPONSE_STATE_KIND_"))
}
