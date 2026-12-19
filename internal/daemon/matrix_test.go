package daemon_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/config"
	"drkr.io/sorana/internal/daemon"
	"drkr.io/sorana/internal/matrix"
	"drkr.io/sorana/internal/matrix/matrixtest"
	"drkr.io/sorana/internal/transport/livekit"
	"maunium.net/go/mautrix/id"
)

const (
	caller         = id.UserID("@alice:example.org")
	callerPassword = "alice-password"
	callerDevice   = id.DeviceID("ALICEPHONE")
)

// matrixCall is a daemon answering Matrix calls from caller in a DM on a
// fake homeserver, with an Agent connected.
type matrixCall struct {
	h      *harness
	hs     *matrixtest.Homeserver
	jwt    *matrixtest.JWTService
	room   id.RoomID
	agent  soranav1.Agent_ConnectClient
	mu     sync.Mutex
	joined [][]livekit.Endpoint
}

func startMatrix(t *testing.T, ringTimeout time.Duration) *matrixCall {
	t.Helper()
	m := &matrixCall{hs: matrixtest.NewHomeserver(t)}
	m.hs.AddUser(caller, callerPassword)
	m.room = m.hs.CreateRoom(matrixtest.UserID, caller)
	m.jwt = matrixtest.NewJWTService(t, "wss://127.0.0.1:7880")
	rk := m.hs.BootstrapCrossSigning(t)
	dir := filepath.Join(tempDir(t), "matrix")
	if _, err := matrix.Provision(t.Context(), matrix.ProvisionOptions{
		Homeserver: m.hs.URL, UserID: matrixtest.UserID, DeviceName: "Sorana", Login: matrix.Login{Password: matrixtest.Password},
		RecoveryKey: func() (string, error) { return rk, nil }, DataDir: dir,
		StorePath: filepath.Join(dir, "crypto.db"), CredentialsPath: filepath.Join(dir, "credentials.json"),
	}); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(tempDir(t), "run", "agent.sock")
	cfg, err := config.Parse(fmt.Appendf(nil, `
socket: {path: %s}
agent: tester
principals:
  - {name: tester, unix_uid: %d, scopes: [agent, call-control]}
providers:
  asr: {kind: fake}
  tts: {kind: fake, sample_rate: 48000}
matrix:
  homeserver: %s
  user_id: "%s"
  data_dir: %s
  allow_users: ["%s"]
  foci: {private_networks: [127.0.0.0/8]}
`, sock, os.Getuid(), m.hs.URL, matrixtest.UserID, dir, caller))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Matrix.RingTimeout = ringTimeout
	d, err := daemon.New(cfg, daemon.Options{Version: "1.2.3"})
	if err != nil {
		t.Fatal(err)
	}
	if err := daemon.FakeMatrixMedia(d, m.jwt.RootCAs(), func(eps []livekit.Endpoint) {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.joined = append(m.joined, eps)
	}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	m.h, _ = serveDaemon(t, cfg, d)
	m.agent = m.h.connect(ctx)
	return m
}

// join writes the caller's membership in the room's call.
func (m *matrixCall) join() {
	sk := "_" + string(caller) + "_" + string(callerDevice) + "_m.call"
	m.hs.Send(caller, callerDevice, m.room, "org.matrix.msc3401.call.member", &sk, map[string]any{
		"application": "m.call", "call_id": "", "scope": "m.room", "device_id": callerDevice,
		"membershipID": "alice-phone", "expires": 4 * time.Hour / time.Millisecond,
		"focus_active":   map[string]any{"type": "livekit", "focus_selection": "oldest_membership"},
		"foci_preferred": []any{map[string]any{"type": "livekit", "livekit_service_url": m.jwt.URL, "livekit_alias": string(m.room)}},
	}, 0)
}

// leave ends the caller's membership.
func (m *matrixCall) leave() {
	sk := "_" + string(caller) + "_" + string(callerDevice) + "_m.call"
	m.hs.Send(caller, callerDevice, m.room, "org.matrix.msc3401.call.member", &sk, map[string]any{}, 0)
}

// next returns the next Engine message matching want, skipping others.
func (m *matrixCall) next(t *testing.T, what string, want func(*soranav1.EngineMessage) bool) *soranav1.EngineMessage {
	t.Helper()
	for {
		msg, err := m.agent.Recv()
		if err != nil {
			t.Fatalf("waiting for %s: %v", what, err)
		}
		if want(msg) {
			return msg
		}
	}
}

// ring waits for call.ring and checks it names the caller and the call.
func (m *matrixCall) ring(t *testing.T) *soranav1.EngineMessage {
	t.Helper()
	msg := m.next(t, "call.ring", func(e *soranav1.EngineMessage) bool { return e.GetCallRing() != nil })
	r := msg.GetCallRing()
	if r.GetCaller() != string(caller) || r.GetMetadata()["matrix.room_id"] != string(m.room) || r.GetMetadata()["integration"] != "matrix" {
		t.Fatalf("call.ring = %v", r)
	}
	return msg
}

func ending(id string) func(*soranav1.EngineMessage) bool {
	return func(e *soranav1.EngineMessage) bool {
		return e.GetSessionId() == id && e.GetSessionState().GetState() == soranav1.SessionStateKind_SESSION_STATE_KIND_ENDING
	}
}

// The Agent answers a Matrix call's call.ring; an accepted call becomes a
// Session whose session.started carries the call's metadata.
func TestMatrixRing(t *testing.T) {
	t.Run("accept", func(t *testing.T) {
		m := startMatrix(t, 30*time.Second)
		m.join()
		ring := m.ring(t)
		if ms := ring.GetCallRing().GetTimeoutMs(); ms != 30000 {
			t.Fatalf("call.ring timeout_ms = %d, want 30000", ms)
		}
		sid := ring.GetSessionId()
		if err := m.agent.Send(&soranav1.AgentMessage{SessionId: sid, Payload: &soranav1.AgentMessage_CallAccept{
			CallAccept: &soranav1.CallAccept{Language: "de"},
		}}); err != nil {
			t.Fatal(err)
		}
		msg := m.next(t, "session.started", func(e *soranav1.EngineMessage) bool { return e.GetSessionStarted() != nil })
		st := msg.GetSessionStarted()
		md := st.GetMetadata()
		if msg.GetSessionId() != sid || st.GetLanguage() != "de" || md["integration"] != "matrix" ||
			md["matrix.room_id"] != string(m.room) || md["matrix.caller"] != string(caller) || md["matrix.slot_id"] == "" {
			t.Fatalf("session.started = %v for %s", msg, sid)
		}
		m.mu.Lock()
		joined := m.joined
		m.mu.Unlock()
		if len(joined) != 1 || len(joined[0]) != 2 || joined[0][0].URL != m.jwt.SFU {
			t.Fatalf("call endpoints = %v, want publish and subscribe on %s", joined, m.jwt.SFU)
		}
		if n := m.h.d.Sessions(); n != 1 {
			t.Fatalf("%d Sessions, want 1", n)
		}
	})

	t.Run("reject", func(t *testing.T) {
		m := startMatrix(t, 30*time.Second)
		m.join()
		sid := m.ring(t).GetSessionId()
		if err := m.agent.Send(&soranav1.AgentMessage{SessionId: sid, Payload: &soranav1.AgentMessage_CallReject{
			CallReject: &soranav1.CallReject{},
		}}); err != nil {
			t.Fatal(err)
		}
		// A rejected call is not joined, and not offered again while the
		// caller stays.
		m.join()
		time.Sleep(300 * time.Millisecond)
		if n := m.h.d.Sessions(); n != 0 {
			t.Fatalf("%d Sessions after a reject", n)
		}
		if w := m.hs.Writes(matrixtest.UserID); len(w) != 0 {
			t.Fatalf("the assistant wrote %v after a reject", w)
		}
		m.leave()
		m.join()
		if again := m.ring(t).GetSessionId(); again == sid {
			t.Fatal("a new call rang under the rejected call's Session ID")
		}
	})

	t.Run("ring timeout", func(t *testing.T) {
		m := startMatrix(t, 500*time.Millisecond)
		m.join()
		ring := m.ring(t)
		if ms := ring.GetCallRing().GetTimeoutMs(); ms != 500 {
			t.Fatalf("call.ring timeout_ms = %d, want 500", ms)
		}
		end := m.next(t, "the ring's end", ending(ring.GetSessionId()))
		if r := end.GetSessionState().GetReason(); r != soranav1.SessionStateReason_SESSION_STATE_REASON_RING_TIMEOUT {
			t.Fatalf("ring ended with %v, want RING_TIMEOUT", r)
		}
		// A late accept starts nothing.
		if err := m.agent.Send(&soranav1.AgentMessage{SessionId: ring.GetSessionId(), Payload: &soranav1.AgentMessage_CallAccept{
			CallAccept: &soranav1.CallAccept{},
		}}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(300 * time.Millisecond)
		if n := m.h.d.Sessions(); n != 0 {
			t.Fatalf("%d Sessions after a late accept", n)
		}
	})

	t.Run("caller gives up", func(t *testing.T) {
		m := startMatrix(t, 30*time.Second)
		m.join()
		sid := m.ring(t).GetSessionId()
		m.leave()
		end := m.next(t, "the ring's end", ending(sid))
		if r := end.GetSessionState().GetReason(); r != soranav1.SessionStateReason_SESSION_STATE_REASON_CALL_ENDED {
			t.Fatalf("ring ended with %v, want CALL_ENDED", r)
		}
	})
}
