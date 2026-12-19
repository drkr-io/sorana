package daemon_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/grpc/codes"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/config"
	"drkr.io/sorana/internal/daemon"
)

// startGoodbye serves a daemon whose goodbye notice is text the fake TTS
// synthesises to about 2.5 s, so a shutdown stays in progress that long.
func startGoodbye(t *testing.T) *harness {
	t.Helper()
	dir := tempDir(t)
	cfg, err := config.Parse(fmt.Appendf(nil, `
socket: {path: %s}
sessions: {shutdown: 20s}
agent: tester
principals:
  - {name: tester, unix_uid: %d, scopes: [agent, call-control]}
providers:
  asr: {kind: fake}
  tts: {kind: fake, sample_rate: 48000}
reactions:
  cache_dir: %s
  kinds:
    - id: notice.goodbye
      variants: [{text: "Sorry, I have to go now. Goodbye and take care."}]
`, filepath.Join(dir, "run", "agent.sock"), os.Getuid(), filepath.Join(dir, "cache")))
	if err != nil {
		t.Fatal(err)
	}
	h, _ := serve(t, cfg, daemon.Options{Version: "1.2.3"})
	return h
}

// shutdownMidResponse starts a Session whose Response r1 is speaking,
// then shuts the daemon down; stopped is closed once Serve returned.
func shutdownMidResponse(t *testing.T, h *harness) (a *agentStream, id string, stopped chan struct{}) {
	t.Helper()
	a = open(t, h.agent, resumeHello())
	id = h.attach(a)
	a.send(responseStart(id, "r1"))
	a.send(responseDelta(id, "r1", 0, "Hello there. The weather today is sunny and warm. Tomorrow brings light rain."))
	a.send(&soranav1.AgentMessage{SessionId: id, Payload: &soranav1.AgentMessage_ResponseDone{
		ResponseDone: &soranav1.ResponseDone{ResponseId: "r1"},
	}})
	a.until(isState("r1", soranav1.ResponseStateKind_RESPONSE_STATE_KIND_SPEAKING))
	// Let some audio publish, so a Delivery report follows.
	time.Sleep(300 * time.Millisecond)
	stopped = make(chan struct{})
	go func() {
		defer close(stopped)
		h.stop()
	}()
	t.Cleanup(func() { <-stopped })
	return a, id, stopped
}

// SIGTERM mid-Response: the Response ends cancelled with reason hangup
// and its Delivery report, the goodbye plays, then ending with reason
// shutdown, and the stream ends with the daemon.
func TestShutdownEndsSessionsInOrder(t *testing.T) {
	h := startGoodbye(t)
	a, id, stopped := shutdownMidResponse(t, h)

	cancelled := a.until(isState("r1", soranav1.ResponseStateKind_RESPONSE_STATE_KIND_CANCELLED))
	if r := cancelled.GetResponseState().GetReason(); r != soranav1.ResponseEndReason_RESPONSE_END_REASON_HANGUP {
		t.Fatalf("r1 cancelled with reason %v, want hangup", r)
	}
	at := time.Now()
	report := a.until(func(m *soranav1.EngineMessage) bool { return m.GetDeliveryReport() != nil })
	if report.GetDeliveryReport().GetResponseId() != "r1" || report.GetSeq() <= cancelled.GetSeq() {
		t.Fatalf("delivery report %v after r1 cancelled at seq %d", report, cancelled.GetSeq())
	}
	end := a.until(isEnding(id, soranav1.SessionStateReason_SESSION_STATE_REASON_SHUTDOWN))
	if end.GetSeq() <= report.GetSeq() {
		t.Fatalf("ending at seq %d, before the delivery report at seq %d", end.GetSeq(), report.GetSeq())
	}
	// The goodbye, about 2.5 s of audio, played between them.
	if d := time.Since(at); d < time.Second {
		t.Errorf("ending %v after the cancel: the goodbye did not play", d)
	}
	var err error
	for err == nil {
		var m *soranav1.EngineMessage
		m, err = a.s.Recv()
		if err == nil && m.GetSessionId() == id {
			t.Errorf("message after ending: %v", m)
		}
	}
	wantCode(t, err, codes.Unavailable)
	<-stopped
}

// No Session starts once the shutdown began.
func TestShutdownRefusesAttach(t *testing.T) {
	h := startGoodbye(t)
	a, _, _ := shutdownMidResponse(t, h)
	// r1 is cancelled once the shutdown began; the goodbye keeps the
	// daemon serving.
	a.until(isState("r1", soranav1.ResponseStateKind_RESPONSE_STATE_KIND_CANCELLED))
	_, err := h.calls.Attach(t.Context(), fakeJoin())
	wantCode(t, err, codes.Unavailable)
}

// A transport that loses its call on its own ends the Session in order
// with reason media_lost.
func TestMediaLossDeliversEnding(t *testing.T) {
	h := startWith(t, "grace: 30s", daemon.Options{})
	a := open(t, h.agent, resumeHello())
	id := h.attach(a)
	a.send(responseStart(id, "r1"))
	a.until(isState("r1", soranav1.ResponseStateKind_RESPONSE_STATE_KIND_PENDING))

	if !daemon.LoseMedia(h.d, id, errors.New("sfu connection lost")) {
		t.Fatal("the session has no fake transport")
	}
	endsOrderly(t, h, a, id, soranav1.SessionStateReason_SESSION_STATE_REASON_MEDIA_LOST)
}

// SIGTERM during a Matrix call ends its Session with reason shutdown and
// leaves the call explicitly: the delayed leave is sent at once instead
// of waiting for its delay.
func TestShutdownLeavesMatrixCall(t *testing.T) {
	m := startMatrix(t, 30*time.Second)
	m.join()
	sid := m.ring(t).GetSessionId()
	if err := m.agent.Send(&soranav1.AgentMessage{SessionId: sid, Payload: &soranav1.AgentMessage_CallAccept{
		CallAccept: &soranav1.CallAccept{},
	}}); err != nil {
		t.Fatal(err)
	}
	m.next(t, "session.started", func(e *soranav1.EngineMessage) bool { return e.GetSessionStarted() != nil })
	for deadline := time.Now().Add(5 * time.Second); len(m.hs.Delayed()) == 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the assistant never scheduled its delayed leave")
		}
	}

	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		m.h.stop()
	}()
	end := m.next(t, "the session's end", ending(sid))
	if r := end.GetSessionState().GetReason(); r != soranav1.SessionStateReason_SESSION_STATE_REASON_SHUTDOWN {
		t.Fatalf("session ended with %v, want SHUTDOWN", r)
	}
	<-stopped
	if d := m.hs.Delayed(); len(d) != 0 {
		t.Fatalf("delayed events %v still scheduled: the call was not left", d)
	}
}

// Degraded local inference is reported to each Agent connection right
// after HelloAck.
func TestDegradedInferenceIsReported(t *testing.T) {
	h := startWith(t, "grace: 30s", daemon.Options{})
	a := open(t, h.agent, resumeHello())
	m := a.until(func(m *soranav1.EngineMessage) bool { return m.GetEngineHealth() != nil })
	e := m.GetEngineHealth()
	if m.GetSessionId() != "" || e.GetComponent() != soranav1.HealthComponent_HEALTH_COMPONENT_LOCAL_INFERENCE ||
		e.GetState() != soranav1.HealthState_HEALTH_STATE_DEGRADED || e.GetDetail() == "" {
		t.Fatalf("engine_health %v, want local inference degraded", m)
	}
}
