package session

import (
	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/clock"
	"drkr.io/sorana/internal/inbox"
	"drkr.io/sorana/internal/session/reaction"
	"drkr.io/sorana/internal/timeline"
)

// agentEvent reports a change of the Agent's connection.
type agentEvent uint8

const (
	// agentLost: the Agent's connection is gone; the Grace window starts.
	agentLost agentEvent = iota + 1
	// agentResumed: the Agent resumed the Session.
	agentResumed
	// agentGone: the Agent will not resume the Session.
	agentGone
)

// Grace-window timer events.
type (
	reconnectNoticeDue struct{ token uint64 }
	graceExpired       struct{ token uint64 }
)

// grace is the Session's view of its Agent's connection.
type grace struct {
	// away: the Agent's connection is lost and the Session waits for a
	// resume.
	away        bool
	token       uint64
	noticeTimer clock.Timer
	graceTimer  clock.Timer
	// bye: the Session is ending without its Agent; it ends once the
	// goodbye closes byeDone.
	bye     bool
	byeDone chan struct{}
	// ending, if set, is sent as session.state ending once the goodbye
	// has played; capTimer cuts a shutdown goodbye.
	ending   soranav1.SessionStateReason
	capTimer clock.Timer
}

// AgentLost reports that the Agent's connection is gone. Responses whose
// text is not done end as cancelled, the open Turn is dropped and inbound
// audio is discarded; Responses whose text is done keep playing. The
// reconnecting notice plays after Scheduling.ReconnectNotice, and the
// Session ends with the goodbye notice after Scheduling.Grace unless
// AgentResumed comes first. It never blocks.
func (s *Session) AgentLost() {
	s.rec.Connection(timeline.ConnectionLost)
	s.ctl.in.Post(inbox.Urgent, agentLost)
}

// AgentResumed reports that the Agent resumed the Session: the Grace
// window ends and the Session listens again. It never blocks.
func (s *Session) AgentResumed() {
	s.rec.Connection(timeline.ConnectionResumed)
	s.ctl.in.Post(inbox.Urgent, agentResumed)
}

// AgentGone reports that the Agent will not resume the Session: it ends
// as if its Grace window expired. It never blocks.
func (s *Session) AgentGone() {
	s.rec.Connection(timeline.ConnectionGone)
	s.ctl.in.Post(inbox.Urgent, agentGone)
}

func (c *controller) onAgentEvent(e agentEvent) {
	switch e {
	case agentLost:
		c.agentLost()
	case agentResumed:
		c.agentResumed()
	case agentGone:
		c.goodbye("agent gone")
	}
}

func (c *controller) agentLost() {
	if c.grace.away || c.grace.bye {
		return
	}
	c.grace.away = true
	c.tracef("agent lost: grace window %dms", c.sched.Grace.Milliseconds())
	for _, r := range append([]*response(nil), c.responses...) {
		if !r.done {
			c.end(r, soranav1.ResponseStateKind_RESPONSE_STATE_KIND_CANCELLED,
				soranav1.ResponseEndReason_RESPONSE_END_REASON_AGENT_DISCONNECTED)
		}
	}
	if t := c.turn; t != nil {
		c.tracef("turn %s dropped", t.id)
		c.discardTurn(t)
		c.turn = nil
		c.stopHesitation()
	}
	c.last = nil
	if !c.suspended {
		c.lis.in.Post(inbox.Normal, listenerEvent{cmd: cmdSuspend, arg: 1})
	}
	c.grace.token++
	tok := c.grace.token
	c.grace.noticeTimer = c.clk.AfterFunc(c.sched.ReconnectNotice, func() {
		c.in.Post(inbox.Normal, reconnectNoticeDue{tok})
	})
	c.grace.graceTimer = c.clk.AfterFunc(c.sched.Grace, func() {
		c.in.Post(inbox.Normal, graceExpired{tok})
	})
	c.startNext()
}

// stopGrace stops the Grace-window timers.
func (c *controller) stopGrace() {
	c.grace.token++
	for _, t := range []clock.Timer{c.grace.noticeTimer, c.grace.graceTimer, c.grace.capTimer} {
		if t != nil {
			t.Stop()
		}
	}
	c.grace.noticeTimer, c.grace.graceTimer, c.grace.capTimer = nil, nil, nil
}

func (c *controller) agentResumed() {
	if !c.grace.away || c.grace.bye {
		return
	}
	c.grace.away = false
	c.stopGrace()
	c.tracef("agent resumed")
	if !c.suspended && !c.asrDown {
		c.lis.in.Post(inbox.Normal, listenerEvent{cmd: cmdSuspend, arg: 0})
	}
	c.startNext()
}

func (c *controller) onReconnectNoticeDue(token uint64) {
	if token != c.grace.token || !c.grace.away {
		return
	}
	c.grace.noticeTimer = nil
	c.onNotice(noticeRequest{kind: reaction.NoticeReconnecting})
}

func (c *controller) onGraceExpired(token uint64) {
	if token != c.grace.token || !c.grace.away {
		return
	}
	c.grace.graceTimer = nil
	c.goodbye("grace window expired")
}

// goodbye ends the Session without its Agent: every Response ends with
// reason hangup, Reactions waiting are dropped, the goodbye notice plays
// and the Session ends once it has. A suspended Session publishes nothing,
// so it ends at once.
func (c *controller) goodbye(why string) {
	if c.grace.bye {
		return
	}
	c.agentLost()
	c.stopGrace()
	c.grace.bye = true
	c.tracef("session ending: %s", why)
	for _, r := range append([]*response(nil), c.responses...) {
		c.end(r, soranav1.ResponseStateKind_RESPONSE_STATE_KIND_CANCELLED,
			soranav1.ResponseEndReason_RESPONSE_END_REASON_HANGUP)
	}
	c.stopCue()
	for _, q := range c.lane {
		if q.timer != nil {
			q.timer.Stop()
		}
		closeDone(q.done)
	}
	c.lane = nil
	c.grace.byeDone = make(chan struct{})
	if c.suspended {
		close(c.grace.byeDone)
		return
	}
	c.onNotice(noticeRequest{kind: reaction.NoticeGoodbye, done: c.grace.byeDone})
}

// endAfterGoodbye ends the Session once its goodbye has played.
func (c *controller) endAfterGoodbye() {
	if c.grace.byeDone == nil {
		return
	}
	select {
	case <-c.grace.byeDone:
	default:
		return
	}
	c.grace.byeDone = nil
	if r := c.grace.ending; r != soranav1.SessionStateReason_SESSION_STATE_REASON_UNSPECIFIED {
		c.emitSessionState(soranav1.SessionStateKind_SESSION_STATE_KIND_ENDING, r)
	}
	c.tracef("goodbye done: session ended")
	c.stop()
	c.shutdown()
}

// synthesised is the code-point offset up to which r's audio is fully
// synthesised.
func (r *response) synthesised() uint64 {
	off := 0
	for i := 0; i < r.written && r.segs[i].done; i++ {
		off = r.segs[i].end
	}
	return uint64(off)
}

// rejectText answers a response.delta over the text limit.
func (c *controller) rejectText(r *response) {
	c.tracef("response %s delta rejected: over %d code points waiting", r.id, c.sched.MaxText)
	c.emit(&soranav1.EngineMessage{Payload: &soranav1.EngineMessage_SessionError{SessionError: &soranav1.SessionError{
		Code:    soranav1.SessionErrorCode_SESSION_ERROR_CODE_TEXT_LIMIT,
		RefId:   r.id,
		Message: "too much response text waiting to be synthesised",
	}}})
}
