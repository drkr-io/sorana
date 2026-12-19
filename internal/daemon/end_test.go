package daemon_test

import (
	"testing"
	"time"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/daemon"
)

// isEnding matches session.state ending with reason for session id.
func isEnding(id string, reason soranav1.SessionStateReason) func(*soranav1.EngineMessage) bool {
	return func(m *soranav1.EngineMessage) bool {
		s := m.GetSessionState()
		return m.GetSessionId() == id && s.GetState() == soranav1.SessionStateKind_SESSION_STATE_KIND_ENDING && s.GetReason() == reason
	}
}

// endsOrderly checks the Agent learns of the end on the stream: ending
// with reason, then the open Response cancelled with reason hangup, and
// the daemon drops the Session.
func endsOrderly(t *testing.T, h *harness, a *agentStream, id string, reason soranav1.SessionStateReason) {
	t.Helper()
	ending := a.until(isEnding(id, reason))
	m := a.until(isState("r1", soranav1.ResponseStateKind_RESPONSE_STATE_KIND_CANCELLED))
	if m.GetResponseState().GetReason() != soranav1.ResponseEndReason_RESPONSE_END_REASON_HANGUP {
		t.Fatalf("r1 ended %v, want reason hangup", m.GetResponseState())
	}
	if m.GetSeq() <= ending.GetSeq() {
		t.Fatalf("r1 cancelled at seq %d, before ending at seq %d", m.GetSeq(), ending.GetSeq())
	}
	h.waitSessions(0, 5*time.Second)
}

// CallControl.Detach ends the Session in order, so the Agent learns of
// it on its stream rather than from session_unknown.
func TestDetachDeliversEnding(t *testing.T) {
	h := startWith(t, "grace: 30s", daemon.Options{})
	a := open(t, h.agent, resumeHello())
	id := h.attach(a)
	a.send(responseStart(id, "r1"))
	a.until(isState("r1", soranav1.ResponseStateKind_RESPONSE_STATE_KIND_PENDING))

	if _, err := h.calls.Detach(t.Context(), &soranav1.DetachRequest{SessionId: id}); err != nil {
		t.Fatal(err)
	}
	endsOrderly(t, h, a, id, soranav1.SessionStateReason_SESSION_STATE_REASON_DETACHED)
}

// session.hangup ends the Session at the Agent's request.
func TestAgentHangupEndsSession(t *testing.T) {
	h := startWith(t, "grace: 30s", daemon.Options{})
	a := open(t, h.agent, resumeHello())
	id := h.attach(a)
	a.send(responseStart(id, "r1"))
	a.until(isState("r1", soranav1.ResponseStateKind_RESPONSE_STATE_KIND_PENDING))

	a.send(&soranav1.AgentMessage{SessionId: id, Payload: &soranav1.AgentMessage_SessionHangup{
		SessionHangup: &soranav1.SessionHangup{},
	}})
	endsOrderly(t, h, a, id, soranav1.SessionStateReason_SESSION_STATE_REASON_AGENT_HANGUP)
}
