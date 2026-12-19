package session

import (
	"time"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/inbox"
	"drkr.io/sorana/internal/session/reaction"
)

// ShutdownGoodbye bounds the goodbye notice a daemon shutdown plays.
const ShutdownGoodbye = 5 * time.Second

// Shutdown events.
type (
	shuttingDown  struct{}
	goodbyeCapped struct{}
)

// Shutdown ends the Session because the daemon is shutting down: every
// open Response ends as cancelled with reason hangup and its Delivery
// report, the open Turn is dropped and Agent messages are ignored, the
// goodbye notice plays for at most ShutdownGoodbye, then session.state
// ending with reason shutdown is sent and the Session stops. A Session
// already saying goodbye after losing its Agent keeps that goodbye. It
// never blocks.
func (s *Session) Shutdown() {
	s.rec.Shutdown()
	s.ctl.in.Post(inbox.Urgent, shuttingDown{})
}

func (c *controller) onShutdown() {
	if c.grace.ending != soranav1.SessionStateReason_SESSION_STATE_REASON_UNSPECIFIED {
		return
	}
	c.grace.ending = soranav1.SessionStateReason_SESSION_STATE_REASON_SHUTDOWN
	c.tracef("session ending: daemon shutting down")
	if !c.grace.bye {
		c.stopGrace()
		c.grace.bye = true
		for _, r := range append([]*response(nil), c.responses...) {
			c.end(r, soranav1.ResponseStateKind_RESPONSE_STATE_KIND_CANCELLED,
				soranav1.ResponseEndReason_RESPONSE_END_REASON_HANGUP)
		}
		if t := c.turn; t != nil {
			c.tracef("turn %s dropped", t.id)
			c.discardTurn(t)
			c.turn = nil
			c.stopHesitation()
		}
		c.last = nil
		// Marked away, nothing resumes the listener while the goodbye
		// plays.
		if !c.suspended && !c.grace.away {
			c.lis.in.Post(inbox.Normal, listenerEvent{cmd: cmdSuspend, arg: 1})
		}
		c.grace.away = true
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
	c.grace.capTimer = c.clk.AfterFunc(ShutdownGoodbye, func() {
		c.in.Post(inbox.Normal, goodbyeCapped{})
	})
}

// onGoodbyeCapped cuts a shutdown goodbye that is still playing or
// waiting once ShutdownGoodbye has passed.
func (c *controller) onGoodbyeCapped() {
	c.grace.capTimer = nil
	bye := c.grace.byeDone
	if bye == nil {
		return
	}
	if q := c.sounding; q != nil && q.done == bye {
		c.tracef("goodbye cut at %dms", ShutdownGoodbye.Milliseconds())
		c.stopCue()
		return
	}
	for i, q := range c.lane {
		if q.done == bye {
			c.lane = append(c.lane[:i], c.lane[i+1:]...)
			c.tracef("goodbye dropped at %dms", ShutdownGoodbye.Milliseconds())
			closeDone(bye)
			return
		}
	}
}
