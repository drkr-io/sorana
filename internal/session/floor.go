package session

import (
	"time"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/inbox"
)

// Scheduling holds the pending-response and Session-state settings. Zero
// fields take the defaults.
type Scheduling struct {
	// FloorGap is how long the user must have been silent before a
	// Response other than the reply to the just-committed Turn starts.
	// Default 1.5 s.
	FloorGap time.Duration
	// PauseCap bounds a playback.pause: a Response the Agent paused and
	// did not resume within it is cancelled. Default 30 s.
	PauseCap time.Duration
	// MaxPending is how many Responses may wait for the Floor; a
	// response.start beyond it is rejected with session.error. Default 8.
	MaxPending int
	// MultipartyEnd is how long a Session stays suspended with more than
	// one remote participant identity before it ends. Default 60 s.
	MultipartyEnd time.Duration
	// MaxText is how many code points of a Response's text may wait to
	// be synthesised; a response.delta beyond it is rejected with
	// session.error. Default 4,000.
	MaxText int
	// Grace is how long the Session outlives its Agent's disconnect, from
	// AgentLost, before the goodbye notice plays and it ends. Default
	// 30 s.
	Grace time.Duration
	// ReconnectNotice is when, after AgentLost, the reconnecting notice
	// plays. Default 2 s.
	ReconnectNotice time.Duration
	// ASRExhaustedEnd is how long a Session stays suspended after its ASR
	// is exhausted before it ends, unless the Agent hangs up. Default
	// 5 min.
	ASRExhaustedEnd time.Duration
}

func (s Scheduling) withDefaults() Scheduling {
	if s.FloorGap <= 0 {
		s.FloorGap = 1500 * time.Millisecond
	}
	if s.PauseCap <= 0 {
		s.PauseCap = 30 * time.Second
	}
	if s.MaxPending <= 0 {
		s.MaxPending = 8
	}
	if s.MultipartyEnd <= 0 {
		s.MultipartyEnd = 60 * time.Second
	}
	if s.ASRExhaustedEnd <= 0 {
		s.ASRExhaustedEnd = 5 * time.Minute
	}
	if s.MaxText <= 0 {
		s.MaxText = 4000
	}
	if s.Grace <= 0 {
		s.Grace = 30 * time.Second
	}
	if s.ReconnectNotice <= 0 {
		s.ReconnectNotice = 2 * time.Second
	}
	return s
}

// Scheduling and Session-state events.
type (
	// floorFree: the Floor gap may have elapsed.
	floorFree struct{ token uint64 }
	// ttlExpired: r's TTL ran out.
	ttlExpired struct{ r *response }
	// pauseCapped: r stayed paused by the Agent for the pause cap.
	pauseCapped struct {
		r     *response
		token uint64
	}
	participantEvent struct {
		identity string
		joined   bool
	}
	multipartyExpired struct{ token uint64 }
)

// started emits session.started. Start calls it before the Session's
// goroutines run, so it is the Session's first message.
func (c *controller) started(cfg Config) {
	caps := &soranav1.SessionCapabilities{
		EmotionInference:    cfg.Emotion != nil,
		AcousticObservation: cfg.Prosody,
		ReactionKinds:       c.rx.Library.Kinds(c.language),
		Speculation:         c.spec.on,
	}
	if inf := cfg.Inference; inf.VAD != "" {
		caps.LocalInference = &soranav1.LocalInference{
			Vad: inf.VAD, TurnDetection: inf.TurnDetection, Degraded: inf.Degraded,
		}
	}
	c.emit(&soranav1.EngineMessage{Payload: &soranav1.EngineMessage_SessionStarted{SessionStarted: &soranav1.SessionStarted{
		Capabilities: caps,
		Participants: append([]string(nil), c.participants...),
		Language:     c.language,
		Metadata:     cfg.Metadata,
	}}})
	if c.rx.Greeting {
		c.in.Post(inbox.Normal, noticeRequest{kind: noticeGreeting})
	}
}

// level ranks a pending Response; lower levels start first. The normal
// reply to the newest committed Turn comes first, then notification, then
// other normal Responses, then background.
func (c *controller) level(r *response) int {
	if r.held {
		return 4 // unplayable until its Draft is confirmed: never next
	}
	switch r.priority {
	case soranav1.ResponsePriority_RESPONSE_PRIORITY_NOTIFICATION:
		return 1
	case soranav1.ResponsePriority_RESPONSE_PRIORITY_BACKGROUND:
		return 3
	}
	if r.turnID != "" && r.turnID == c.committed {
		return 0
	}
	return 2
}

// startNext plays a waiting Reaction if it may, then starts the first
// pending Response in queue order if the Floor is free: no open Turn, no
// active Response, the Session not suspended. Only the reply to the
// just-committed Turn starts at once; any other waits until the user has
// been silent for the Floor gap.
func (c *controller) startNext() {
	c.playCue()
	if c.active != nil || c.turn != nil || c.suspended || c.asrDown || c.listeningOnly || c.ctx.Err() != nil {
		return
	}
	var next *response
	best := 4
	for _, r := range c.responses {
		if l := c.level(r); l < best {
			next, best = r, l
		}
	}
	if next == nil {
		return
	}
	if best > 0 && c.spoke {
		if due := c.lastSpoke.Add(c.sched.FloorGap); due.After(c.clk.Now()) {
			c.armFloor(due)
			return
		}
	}
	c.start(next)
}

// armFloor makes startNext run again at due.
func (c *controller) armFloor(due time.Time) {
	if c.floorTimer != nil {
		if c.floorDue.Equal(due) {
			return
		}
		c.floorTimer.Stop()
	}
	c.floorToken++
	tok := c.floorToken
	c.floorDue = due
	c.tracef("floor gap: next response waits %dms", due.Sub(c.clk.Now()).Milliseconds())
	c.floorTimer = c.clk.AfterFunc(due.Sub(c.clk.Now()), func() {
		c.in.Post(inbox.Normal, floorFree{tok})
	})
}

func (c *controller) onFloorFree(token uint64) {
	if token != c.floorToken {
		return
	}
	c.floorTimer = nil
	c.startNext()
}

// userSpoke records the end of user speech: the last voiced frame, which
// precedes the VAD stop by the VAD stop silence.
func (c *controller) userSpoke() {
	c.spoke = true
	c.lastSpoke = c.clk.Now().Add(-c.tt.VADStop)
}

// pendingCount counts Responses waiting for the Floor.
func (c *controller) pendingCount() int {
	n := 0
	for _, r := range c.responses {
		if r != c.active {
			n++
		}
	}
	return n
}

// rejectPending answers a response.start over the pending limit.
func (c *controller) rejectPending(id string) {
	c.tracef("response %s rejected: %d responses pending", id, c.sched.MaxPending)
	c.emit(&soranav1.EngineMessage{Payload: &soranav1.EngineMessage_SessionError{SessionError: &soranav1.SessionError{
		Code:    soranav1.SessionErrorCode_SESSION_ERROR_CODE_PENDING_LIMIT,
		RefId:   id,
		Message: "too many pending responses",
	}}})
}

// armTTL expires r once its TTL runs out, pending or speaking.
func (c *controller) armTTL(r *response, ttl time.Duration) {
	r.ttlTimer = c.clk.AfterFunc(ttl, func() {
		c.in.Post(inbox.Normal, ttlExpired{r})
	})
}

func (c *controller) onTTLExpired(r *response) {
	if c.response(r.id) != r {
		return
	}
	r.ttlTimer = nil
	c.tracef("response %s ttl expired", r.id)
	c.end(r, soranav1.ResponseStateKind_RESPONSE_STATE_KIND_EXPIRED,
		soranav1.ResponseEndReason_RESPONSE_END_REASON_TTL)
}

// armPauseCap cancels r if the Agent leaves it paused for the pause cap.
func (c *controller) armPauseCap(r *response) {
	r.pauseToken++
	tok := r.pauseToken
	r.pauseTimer = c.clk.AfterFunc(c.sched.PauseCap, func() {
		c.in.Post(inbox.Normal, pauseCapped{r: r, token: tok})
	})
}

func (c *controller) stopPauseCap(r *response) {
	if r.pauseTimer == nil {
		return
	}
	r.pauseToken++
	r.pauseTimer.Stop()
	r.pauseTimer = nil
}

func (c *controller) onPauseCapped(e pauseCapped) {
	r := e.r
	if c.response(r.id) != r || e.token != r.pauseToken || !r.agentPaused {
		return
	}
	r.pauseTimer = nil
	c.tracef("response %s paused for the pause cap: cancelled", r.id)
	c.end(r, soranav1.ResponseStateKind_RESPONSE_STATE_KIND_CANCELLED,
		soranav1.ResponseEndReason_RESPONSE_END_REASON_PAUSE_CAP)
}

// onParticipant tracks distinct remote participant identities. More than
// one suspends the Session; back to one resumes it.
func (c *controller) onParticipant(e participantEvent) {
	if e.identity == "" {
		return
	}
	i := -1
	for k, p := range c.participants {
		if p == e.identity {
			i = k
			break
		}
	}
	if e.joined {
		if i >= 0 {
			return
		}
		c.participants = append(c.participants, e.identity)
		c.tracef("participant joined (%d in call)", len(c.participants))
		c.emit(&soranav1.EngineMessage{Payload: &soranav1.EngineMessage_ParticipantJoined{ParticipantJoined: &soranav1.ParticipantJoined{
			ParticipantIdentity: e.identity,
		}}})
		if len(c.participants) > 1 && !c.suspended {
			c.suspend()
		}
		return
	}
	if i < 0 {
		return
	}
	c.participants = append(c.participants[:i], c.participants[i+1:]...)
	c.tracef("participant left (%d in call)", len(c.participants))
	c.emit(&soranav1.EngineMessage{Payload: &soranav1.EngineMessage_ParticipantLeft{ParticipantLeft: &soranav1.ParticipantLeft{
		ParticipantIdentity: e.identity,
	}}})
	if len(c.participants) <= 1 && c.suspended {
		c.unsuspend()
	}
}

func (c *controller) emitSessionState(s soranav1.SessionStateKind, why soranav1.SessionStateReason) {
	c.emit(&soranav1.EngineMessage{Payload: &soranav1.EngineMessage_SessionState{SessionState: &soranav1.SessionState{
		State: s, Reason: why,
	}}})
}

// suspend stops publishing and listening while the call is not one-to-one:
// the speaker holds its audio, the listener drops inbound audio, the open
// Turn is dropped and a speaking Response pauses under its Generation. It
// ends the Session after MultipartyEnd.
func (c *controller) suspend() {
	c.suspended = true
	c.tracef("session suspended: multiparty")
	c.emitSessionState(soranav1.SessionStateKind_SESSION_STATE_KIND_SUSPENDED,
		soranav1.SessionStateReason_SESSION_STATE_REASON_MULTIPARTY)
	c.mpToken++
	tok := c.mpToken
	c.mpTimer = c.clk.AfterFunc(c.sched.MultipartyEnd, func() {
		c.in.Post(inbox.Normal, multipartyExpired{tok})
	})
	c.lis.in.Post(inbox.Normal, listenerEvent{cmd: cmdSuspend, arg: 1})
	c.spk.in.Post(inbox.Normal, speakerEvent{cmd: spkHold, hold: true})
	if t := c.turn; t != nil {
		c.tracef("turn %s dropped", t.id)
		c.discardTurn(t)
		c.turn = nil
		c.stopHesitation()
	}
	c.last = nil
	c.overlapping, c.confirming = false, false
	c.stopFalseInterruption()
	c.spk.duck.Store(false)
	if r := c.active; r != nil && r.started && !r.agentPaused {
		if !r.overlap {
			c.pause(r)
		}
		r.overlap, r.suspended = false, true
	}
	c.stopCue()
}

// unsuspend resumes the Session once it is one-to-one again.
func (c *controller) unsuspend() {
	c.suspended = false
	if c.mpTimer != nil {
		c.mpToken++
		c.mpTimer.Stop()
		c.mpTimer = nil
	}
	if c.asrDown {
		c.tracef("session one-to-one, still suspended: asr exhausted")
		c.emitSessionState(soranav1.SessionStateKind_SESSION_STATE_KIND_SUSPENDED,
			soranav1.SessionStateReason_SESSION_STATE_REASON_ASR_EXHAUSTED)
	} else {
		c.tracef("session active: one-to-one")
		c.emitSessionState(soranav1.SessionStateKind_SESSION_STATE_KIND_ACTIVE,
			soranav1.SessionStateReason_SESSION_STATE_REASON_ONE_TO_ONE)
	}
	c.lis.in.Post(inbox.Normal, listenerEvent{cmd: cmdSuspend, arg: b2i(c.grace.away || c.asrDown)})
	c.spk.in.Post(inbox.Normal, speakerEvent{cmd: spkHold, hold: false})
	if r := c.active; r != nil && r.suspended {
		r.suspended = false
		if !r.agentPaused {
			c.resume(r)
		}
	}
	c.startNext()
}

func (c *controller) onMultipartyExpired(token uint64) {
	if token != c.mpToken || !c.suspended {
		return
	}
	c.mpTimer = nil
	c.tracef("session ending: not one-to-one for %dms", c.sched.MultipartyEnd.Milliseconds())
	c.emitSessionState(soranav1.SessionStateKind_SESSION_STATE_KIND_ENDING,
		soranav1.SessionStateReason_SESSION_STATE_REASON_MULTIPARTY_TIMEOUT)
	// End the Responses now rather than when the loop notices: the
	// Session ends at this instant.
	c.stop()
	c.shutdown()
}
