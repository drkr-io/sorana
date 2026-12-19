package daemon_test

import (
	"context"
	"testing"
	"time"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/matrix/matrixtest"
	"maunium.net/go/mautrix/id"
)

// dialMatrix is startMatrix with the JWT service named in the client
// well-known, so the assistant can dial.
func dialMatrix(t *testing.T) *matrixCall {
	t.Helper()
	m := startMatrix(t, 30*time.Second)
	m.hs.SetWellKnownFoci(map[string]any{"type": "livekit", "livekit_service_url": m.jwt.URL})
	return m
}

func (m *matrixCall) dial(t *testing.T, d *soranav1.CallDial) {
	t.Helper()
	if err := m.agent.Send(&soranav1.AgentMessage{Payload: &soranav1.AgentMessage_CallDial{CallDial: d}}); err != nil {
		t.Fatal(err)
	}
}

// dialResult waits for the call.dial_result of key.
func (m *matrixCall) dialResult(t *testing.T, key string) *soranav1.EngineMessage {
	t.Helper()
	return m.next(t, "call.dial_result", func(e *soranav1.EngineMessage) bool {
		return e.GetCallDialResult().GetIdempotencyKey() == key
	})
}

// rings lists the assistant's current-format ring events.
func (m *matrixCall) rings() []id.EventID {
	var out []id.EventID
	for _, w := range m.hs.Writes(matrixtest.UserID) {
		if w.Type == "org.matrix.msc4075.rtc.notification" {
			out = append(out, w.EventID)
		}
	}
	return out
}

func toCaller(key string) *soranav1.CallDial {
	return &soranav1.CallDial{IdempotencyKey: key, Destination: &soranav1.CallDial_MatrixUser{MatrixUser: string(caller)}, Language: "de"}
}

// The Agent dials a Matrix user over its stream: call.dial_result names
// the dialled Session, a retried key gets the same Session without a
// second ring, and once the user joins session.started follows on it,
// with no call.ring.
func TestMatrixDial(t *testing.T) {
	t.Run("answered", func(t *testing.T) {
		m := dialMatrix(t)
		hello, err := m.h.agent.Connect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if err := hello.Send(&soranav1.AgentMessage{Payload: &soranav1.AgentMessage_Hello{Hello: &soranav1.Hello{ClientName: "probe"}}}); err != nil {
			t.Fatal(err)
		}
		ack, err := hello.Recv()
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, f := range ack.GetHelloAck().GetFeatures() {
			found = found || f == "call.dial"
		}
		if !found {
			t.Fatalf("HelloAck features %v lack call.dial", ack.GetHelloAck().GetFeatures())
		}
		// The probe replaced the Agent's stream; reconnect it.
		_ = hello.CloseSend()
		m.agent = m.h.connect(t.Context())

		m.dial(t, toCaller("k1"))
		first := m.dialResult(t, "k1")
		sid := first.GetSessionId()
		if first.GetCallDialResult().GetOutcome() != soranav1.CallDialOutcome_CALL_DIAL_OUTCOME_RINGING || sid == "" || first.GetSeq() != 0 {
			t.Fatalf("call.dial_result = %v", first)
		}
		m.dial(t, toCaller("k1"))
		again := m.dialResult(t, "k1")
		if again.GetSessionId() != sid || again.GetCallDialResult().GetOutcome() != soranav1.CallDialOutcome_CALL_DIAL_OUTCOME_RINGING {
			t.Fatalf("duplicate call.dial_result = %v, want ringing under %s", again, sid)
		}
		if r := m.rings(); len(r) != 1 {
			t.Fatalf("%d rings sent, want 1 for a duplicate key", len(r))
		}

		m.join()
		msg := m.next(t, "session.started", func(e *soranav1.EngineMessage) bool {
			if e.GetCallRing() != nil {
				t.Fatalf("a dialled call rang the Agent: %v", e)
			}
			return e.GetSessionStarted() != nil
		})
		st := msg.GetSessionStarted()
		if msg.GetSessionId() != sid || st.GetLanguage() != "de" || st.GetMetadata()["matrix.direction"] != "outbound" ||
			st.GetMetadata()["matrix.caller"] != string(caller) {
			t.Fatalf("session.started = %v, want Session %s in de", msg, sid)
		}
		if n := m.h.d.Sessions(); n != 1 {
			t.Fatalf("%d Sessions, want 1", n)
		}
	})

	t.Run("declined", func(t *testing.T) {
		m := dialMatrix(t)
		m.dial(t, toCaller("k2"))
		sid := m.dialResult(t, "k2").GetSessionId()
		m.hs.Send(caller, callerDevice, m.room, "org.matrix.msc4310.rtc.decline", nil, map[string]any{
			"m.relates_to": map[string]any{"rel_type": "m.reference", "event_id": m.rings()[0]},
		}, 0)
		end := m.next(t, "the dial's end", ending(sid))
		if r := end.GetSessionState().GetReason(); r != soranav1.SessionStateReason_SESSION_STATE_REASON_CALL_DECLINED || end.GetSeq() != 0 {
			t.Fatalf("dial ended with %v, want CALL_DECLINED", end)
		}
		// The key still answers with the first result; nothing rings again.
		m.dial(t, toCaller("k2"))
		if got := m.dialResult(t, "k2").GetSessionId(); got != sid {
			t.Fatalf("retried key got Session %q, want %q", got, sid)
		}
		if r := m.rings(); len(r) != 1 {
			t.Fatalf("%d rings sent, want 1", len(r))
		}
	})

	t.Run("hangup while ringing", func(t *testing.T) {
		m := dialMatrix(t)
		m.dial(t, toCaller("k3"))
		sid := m.dialResult(t, "k3").GetSessionId()
		if err := m.agent.Send(&soranav1.AgentMessage{SessionId: sid, Payload: &soranav1.AgentMessage_SessionHangup{
			SessionHangup: &soranav1.SessionHangup{},
		}}); err != nil {
			t.Fatal(err)
		}
		end := m.next(t, "the dial's end", ending(sid))
		if r := end.GetSessionState().GetReason(); r != soranav1.SessionStateReason_SESSION_STATE_REASON_AGENT_HANGUP {
			t.Fatalf("dial ended with %v, want AGENT_HANGUP", r)
		}
	})

	t.Run("refused", func(t *testing.T) {
		m := dialMatrix(t)
		m.dial(t, &soranav1.CallDial{IdempotencyKey: "k4", Destination: &soranav1.CallDial_MatrixRoom{MatrixRoom: string(m.room)}})
		res := m.dialResult(t, "k4")
		if res.GetCallDialResult().GetOutcome() != soranav1.CallDialOutcome_CALL_DIAL_OUTCOME_REFUSED || res.GetSessionId() != "" {
			t.Fatalf("dial of a room not allow-listed = %v, want refused", res)
		}
		if n := m.hs.CreateRoomRequests(); n != 0 || len(m.hs.Writes(matrixtest.UserID)) != 0 {
			t.Fatalf("a refused dial reached the homeserver: %d createRoom, writes %v", n, m.hs.Writes(matrixtest.UserID))
		}
	})
}
