package daemon_test

import (
	"slices"
	"testing"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/daemon"
)

// An Agent announcing usage.summary and usage.report gets the Session's
// final usage.summary, with its reported tokens, when the Session ends.
func TestUsageSummaryAtSessionEnd(t *testing.T) {
	h := startWith(t, "", daemon.Options{})
	a := open(t, h.agent, &soranav1.Hello{ClientName: "test", Features: []string{"usage.summary", "usage.report"}})
	for _, f := range []string{"usage.summary", "usage.report"} {
		if !slices.Contains(a.ack.GetFeatures(), f) {
			t.Errorf("HelloAck features %v, want %s", a.ack.GetFeatures(), f)
		}
	}
	id := h.attach(a)
	a.send(&soranav1.AgentMessage{SessionId: id, Payload: &soranav1.AgentMessage_UsageReport{
		UsageReport: &soranav1.UsageReport{Model: "m1", InputTokens: 12, OutputTokens: 3},
	}})
	// The Session handles the Agent's messages in order: once r1 is
	// pending, the report is in.
	a.send(responseStart(id, "r1"))
	a.until(isState("r1", soranav1.ResponseStateKind_RESPONSE_STATE_KIND_PENDING))
	if _, err := h.calls.Detach(t.Context(), &soranav1.DetachRequest{SessionId: id}); err != nil {
		t.Fatal(err)
	}
	m := a.until(func(m *soranav1.EngineMessage) bool { return m.GetUsageSummary() != nil })
	s := m.GetUsageSummary()
	if m.GetSessionId() != id || !s.GetFinal() {
		t.Fatalf("usage.summary %v, want the final one of Session %s", m, id)
	}
	if ag := s.GetAgent(); len(ag) != 1 || ag[0].GetModel() != "m1" || ag[0].GetInputTokens() != 12 || ag[0].GetOutputTokens() != 3 {
		t.Errorf("agent usage %v, want m1 with 12 input and 3 output tokens", ag)
	}
}

// An Agent that does not announce usage.summary never receives one.
func TestUsageSummaryNeedsFeature(t *testing.T) {
	h := startWith(t, "", daemon.Options{})
	a := open(t, h.agent, &soranav1.Hello{ClientName: "test"})
	first := h.attach(a)
	if _, err := h.calls.Detach(t.Context(), &soranav1.DetachRequest{SessionId: first}); err != nil {
		t.Fatal(err)
	}
	// Detach returns once the first Session has ended, so its final
	// summary, had it been sent, comes before the next session.started.
	r, err := h.calls.Attach(t.Context(), fakeJoin())
	if err != nil {
		t.Fatal(err)
	}
	a.until(func(m *soranav1.EngineMessage) bool {
		if m.GetUsageSummary() != nil {
			t.Fatalf("usage.summary %v sent to an Agent without the feature", m)
		}
		return m.GetSessionStarted() != nil && m.GetSessionId() == r.GetSessionId()
	})
}
