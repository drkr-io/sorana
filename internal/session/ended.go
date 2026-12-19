package session

import (
	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/inbox"
)

// callEnded reports that the call ended outside Sorana.
type callEnded struct{ reason soranav1.SessionStateReason }

// End ends the Session because its call ended outside Sorana, for example
// when the Integration's call membership expired: session.state ending
// with reason, then every open Response ends with reason hangup and its
// Delivery report, and the Session stops. It never blocks.
func (s *Session) End(reason soranav1.SessionStateReason) {
	s.rec.CallEnded(reason)
	s.ctl.in.Post(inbox.Urgent, callEnded{reason})
}

func (c *controller) onCallEnded(reason soranav1.SessionStateReason) {
	c.tracef("session ending: call ended (%s)", reason)
	c.emitSessionState(soranav1.SessionStateKind_SESSION_STATE_KIND_ENDING, reason)
	c.stop()
	c.shutdown()
}
