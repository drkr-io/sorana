package daemon_test

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/config"
	"drkr.io/sorana/internal/daemon"
)

// startWith serves a config like start's, with extra YAML under sessions.
func startWith(t *testing.T, sessions string, opts daemon.Options) *harness {
	t.Helper()
	sock := filepath.Join(tempDir(t), "run", "agent.sock")
	cfg, err := config.Parse(fmt.Appendf(nil, `
socket: {path: %s}
sessions: {%s}
agent: tester
principals:
  - {name: tester, unix_uid: %d, scopes: [agent, call-control]}
providers:
  asr: {kind: fake}
  tts: {kind: fake, sample_rate: 48000}
`, sock, sessions, os.Getuid()))
	if err != nil {
		t.Fatal(err)
	}
	opts.Version = "1.2.3"
	h, _ := serve(t, cfg, opts)
	return h
}

// agentStream is an Agent connection whose stream ends with its context.
type agentStream struct {
	t      *testing.T
	s      soranav1.Agent_ConnectClient
	cancel context.CancelFunc
	ack    *soranav1.HelloAck
}

// open connects with hello and returns the stream after HelloAck.
func open(t *testing.T, c soranav1.AgentClient, hello *soranav1.Hello) *agentStream {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	s, err := c.Connect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Send(&soranav1.AgentMessage{Payload: &soranav1.AgentMessage_Hello{Hello: hello}}); err != nil {
		t.Fatal(err)
	}
	m, err := s.Recv()
	if err != nil {
		t.Fatal(err)
	}
	if m.GetHelloAck() == nil {
		t.Fatalf("first message %v, want HelloAck", m)
	}
	return &agentStream{t: t, s: s, cancel: cancel, ack: m.GetHelloAck()}
}

func resumeHello(resume ...*soranav1.SessionResume) *soranav1.Hello {
	return &soranav1.Hello{ClientName: "test", Features: []string{"resume"}, Resume: resume}
}

// until receives messages until one satisfies ok, and returns it.
func (a *agentStream) until(ok func(*soranav1.EngineMessage) bool) *soranav1.EngineMessage {
	a.t.Helper()
	for {
		m, err := a.s.Recv()
		if err != nil {
			a.t.Fatalf("Recv: %v", err)
		}
		if ok(m) {
			return m
		}
	}
}

func (a *agentStream) send(m *soranav1.AgentMessage) {
	a.t.Helper()
	if err := a.s.Send(m); err != nil {
		a.t.Fatal(err)
	}
}

// drop ends the connection as a network failure would.
func (a *agentStream) drop() { a.cancel() }

func responseStart(session, id string) *soranav1.AgentMessage {
	return &soranav1.AgentMessage{SessionId: session, Payload: &soranav1.AgentMessage_ResponseStart{
		ResponseStart: &soranav1.ResponseStart{ResponseId: id},
	}}
}

func responseDelta(session, id string, offset uint64, text string) *soranav1.AgentMessage {
	return &soranav1.AgentMessage{SessionId: session, Payload: &soranav1.AgentMessage_ResponseDelta{
		ResponseDelta: &soranav1.ResponseDelta{ResponseId: id, Offset: offset, Text: text},
	}}
}

func isState(id string, state soranav1.ResponseStateKind) func(*soranav1.EngineMessage) bool {
	return func(m *soranav1.EngineMessage) bool {
		s := m.GetResponseState()
		return s.GetResponseId() == id && s.GetState() == state
	}
}

// inSession matches messages in a Session's seq stream, skipping
// connection-level ones such as engine.health: the Session's disconnect
// handling runs on its own controller, so its messages may reach the
// stream after the daemon's health replay on the new connection.
func inSession(m *soranav1.EngineMessage) bool { return m.GetSessionId() != "" }

func isError(code soranav1.SessionErrorCode) func(*soranav1.EngineMessage) bool {
	return func(m *soranav1.EngineMessage) bool { return m.GetSessionError().GetCode() == code }
}

// attach starts a Session and waits for its session.started on a.
func (h *harness) attach(a *agentStream) string {
	h.t.Helper()
	r, err := h.calls.Attach(h.t.Context(), fakeJoin())
	if err != nil {
		h.t.Fatal(err)
	}
	id := r.GetSessionId()
	m := a.until(func(m *soranav1.EngineMessage) bool { return m.GetSessionStarted() != nil })
	if m.GetSessionId() != id || m.GetSeq() != 1 {
		h.t.Fatalf("session.started %v, want session %s seq 1", m, id)
	}
	return id
}

// waitSessions waits until the daemon runs n Sessions.
func (h *harness) waitSessions(n int, within time.Duration) {
	h.t.Helper()
	deadline := time.Now().Add(within)
	for h.d.Sessions() != n {
		if time.Now().After(deadline) {
			h.t.Fatalf("Sessions() = %d after %v, want %d", h.d.Sessions(), within, n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestHelloNegotiatesFeatures(t *testing.T) {
	h := startWith(t, "", daemon.Options{})
	a := open(t, h.agent, &soranav1.Hello{ClientName: "test"})
	if !slices.Contains(a.ack.GetFeatures(), "resume") {
		t.Errorf("HelloAck features %v, want resume", a.ack.GetFeatures())
	}
	a.drop()

	// Resuming without announcing the feature is refused.
	s, err := h.agent.Connect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	hello := resumeHello(&soranav1.SessionResume{SessionId: "x"})
	hello.Features = nil
	if err := s.Send(&soranav1.AgentMessage{Payload: &soranav1.AgentMessage_Hello{Hello: hello}}); err != nil {
		t.Fatal(err)
	}
	_, err = s.Recv()
	wantCode(t, err, codes.InvalidArgument)
}

// A dropped Agent resumes from last_seq: it first gets what it missed,
// including its unfinished Response cancelled by the disconnect, in seq
// order, and then the Session goes on.
func TestResumeReplaysFromLastSeq(t *testing.T) {
	h := startWith(t, "grace: 30s", daemon.Options{})
	a := open(t, h.agent, resumeHello())
	id := h.attach(a)
	a.send(responseStart(id, "r1"))
	pending := a.until(isState("r1", soranav1.ResponseStateKind_RESPONSE_STATE_KIND_PENDING))
	a.drop()

	b := open(t, h.agent, resumeHello(&soranav1.SessionResume{SessionId: id, LastSeq: pending.GetSeq()}))
	m := b.until(inSession)
	st := m.GetResponseState()
	if m.GetSessionId() != id || m.GetSeq() != pending.GetSeq()+1 ||
		st.GetResponseId() != "r1" || st.GetState() != soranav1.ResponseStateKind_RESPONSE_STATE_KIND_CANCELLED ||
		st.GetReason() != soranav1.ResponseEndReason_RESPONSE_END_REASON_AGENT_DISCONNECTED {
		t.Fatalf("first message after resume %v, want r1 cancelled (agent_disconnected) at seq %d", m, pending.GetSeq()+1)
	}
	b.send(responseStart(id, "r2"))
	m = b.until(isState("r2", soranav1.ResponseStateKind_RESPONSE_STATE_KIND_PENDING))
	if m.GetSeq() != pending.GetSeq()+2 {
		t.Errorf("r2 pending at seq %d, want %d", m.GetSeq(), pending.GetSeq()+2)
	}
	if n := h.d.Sessions(); n != 1 {
		t.Errorf("Sessions() = %d after resume, want 1", n)
	}
}

// Once messages after last_seq have left the replay ring, the resume is
// rejected with session.error and the Session ends.
func TestResumeAfterRingOverflowIsRejected(t *testing.T) {
	h := startWith(t, "grace: 30s, replay: 4", daemon.Options{})
	a := open(t, h.agent, resumeHello())
	id := h.attach(a)
	for i := range 6 {
		a.send(responseStart(id, fmt.Sprint("r", i)))
	}
	a.until(isState("r5", soranav1.ResponseStateKind_RESPONSE_STATE_KIND_PENDING))
	a.drop()

	b := open(t, h.agent, resumeHello(&soranav1.SessionResume{SessionId: id, LastSeq: 1}))
	m := b.until(inSession)
	if e := m.GetSessionError(); m.GetSessionId() != id || e.GetRefId() != id ||
		e.GetCode() != soranav1.SessionErrorCode_SESSION_ERROR_CODE_RESUME_REJECTED {
		t.Fatalf("answer to an overflowed resume %v, want session.error resume_rejected for %s", m, id)
	}
	h.waitSessions(0, 5*time.Second)
}

// Resuming a Session that does not exist is answered with session.error,
// as is a message for one.
func TestUnknownSession(t *testing.T) {
	h := startWith(t, "", daemon.Options{})
	a := open(t, h.agent, resumeHello(&soranav1.SessionResume{SessionId: "gone", LastSeq: 3}))
	m := a.until(inSession)
	if e := m.GetSessionError(); e.GetCode() != soranav1.SessionErrorCode_SESSION_ERROR_CODE_SESSION_UNKNOWN || e.GetRefId() != "gone" {
		t.Fatalf("answer %v, want session.error session_unknown for gone", m)
	}
	a.send(responseStart("nope", "r1"))
	m = a.until(inSession)
	if e := m.GetSessionError(); e.GetCode() != soranav1.SessionErrorCode_SESSION_ERROR_CODE_SESSION_UNKNOWN || e.GetRefId() != "nope" {
		t.Fatalf("answer %v, want session.error session_unknown for nope", m)
	}
}

// Without a resume the Session survives for the Grace window, from
// detection, and then ends. Attach is refused while no Agent is connected.
func TestGraceWindowExpiry(t *testing.T) {
	const grace = time.Second
	h := startWith(t, "grace: 1s", daemon.Options{})
	a := open(t, h.agent, resumeHello())
	h.attach(a)
	a.drop()
	lost := time.Now()

	h.waitSessions(1, time.Second) // nothing ends it before the window
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, err := h.calls.Attach(t.Context(), fakeJoin())
		if err != nil {
			wantCode(t, err, codes.FailedPrecondition)
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Attach still accepted after the Agent dropped")
		}
		// The drop was not yet detected; this Session ends with the other.
		time.Sleep(10 * time.Millisecond)
	}
	h.waitSessions(0, 5*time.Second)
	if took := time.Since(lost); took < grace {
		t.Errorf("Session ended %v after the drop, before the %v Grace window", took, grace)
	}
}

// A new connection from the same Principal replaces the old one; the
// Sessions it resumes go on in seq order, and those it does not name end.
func TestReplacementConnection(t *testing.T) {
	h := startWith(t, "grace: 30s", daemon.Options{})
	a := open(t, h.agent, resumeHello())
	kept := h.attach(a)
	dropped := h.attach(a)

	b := open(t, h.agent, resumeHello(&soranav1.SessionResume{SessionId: kept, LastSeq: 1}))
	if _, err := a.s.Recv(); err == nil {
		t.Fatal("the replaced stream still receives")
	} else {
		wantCode(t, err, codes.Aborted)
	}
	h.waitSessions(1, 5*time.Second)

	b.send(responseStart(kept, "r1"))
	m := b.until(isState("r1", soranav1.ResponseStateKind_RESPONSE_STATE_KIND_PENDING))
	if m.GetSessionId() != kept || m.GetSeq() != 2 {
		t.Errorf("r1 pending %v, want session %s seq 2", m, kept)
	}
	b.send(responseStart(dropped, "r1"))
	b.until(isError(soranav1.SessionErrorCode_SESSION_ERROR_CODE_SESSION_UNKNOWN))
}

// Over-limit messages are rejected with session.error naming them, and
// the stream goes on.
func TestLimits(t *testing.T) {
	h := startWith(t, "", daemon.Options{})
	a := open(t, h.agent, resumeHello())
	id := h.attach(a)

	// The first Response takes the Floor; eight more wait; the tenth is
	// over the pending limit.
	for i := range 10 {
		a.send(responseStart(id, fmt.Sprint("r", i)))
	}
	m := a.until(isError(soranav1.SessionErrorCode_SESSION_ERROR_CODE_PENDING_LIMIT))
	if got := m.GetSessionError().GetRefId(); got != "r9" {
		t.Errorf("pending_limit ref_id %q, want r9", got)
	}

	a.send(responseDelta(id, "r1", 0, strings.Repeat("a", 4001)))
	m = a.until(isError(soranav1.SessionErrorCode_SESSION_ERROR_CODE_TEXT_LIMIT))
	if got := m.GetSessionError().GetRefId(); got != "r1" {
		t.Errorf("text_limit ref_id %q, want r1", got)
	}

	// The stream still works: a cancel is answered.
	a.send(&soranav1.AgentMessage{SessionId: id, Payload: &soranav1.AgentMessage_ResponseCancel{
		ResponseCancel: &soranav1.ResponseCancel{ResponseId: "r1"},
	}})
	a.until(isState("r1", soranav1.ResponseStateKind_RESPONSE_STATE_KIND_CANCELLED))
}

// An Agent whose connection stops answering keepalive pings is dropped,
// and its Sessions end after the Grace window.
func TestKeepaliveLossDisconnects(t *testing.T) {
	h := startWith(t, "grace: 500ms", daemon.Options{KeepaliveTime: time.Second, KeepaliveTimeout: 500 * time.Millisecond})
	p := newProxy(t, h.sock)
	conn, err := grpc.NewClient("unix://"+p.path, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	a := open(t, soranav1.NewAgentClient(conn), resumeHello())
	h.attach(a)

	p.freeze()
	frozen := time.Now()
	h.waitSessions(0, 10*time.Second)
	// Detection needs the keepalive interval and timeout, then the Grace
	// window runs.
	if took := time.Since(frozen); took < 1500*time.Millisecond {
		t.Errorf("Session ended %v after the connection froze, before keepalive could detect it", took)
	}
	a.drop()
}

// An Agent that stops reading fills its Session's edge; once the edge
// stays full past its deadline the Session treats the Agent as
// disconnected, and the Agent can then resume from the ring on a new
// connection.
func TestStalledAgentEdgeDisconnects(t *testing.T) {
	logs := &syncBuffer{}
	h := startWith(t, "grace: 30s, replay: 5000", daemon.Options{
		Log:       slog.New(slog.NewTextHandler(logs, nil)),
		EdgeBound: 8, EdgeDeadline: 300 * time.Millisecond,
	})
	// Small flow-control windows so the daemon's sends block soon after
	// the Agent stops reading.
	conn, err := grpc.NewClient("unix://"+h.sock, grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithInitialWindowSize(1<<16), grpc.WithInitialConnWindowSize(1<<16))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	a := open(t, soranav1.NewAgentClient(conn), resumeHello())
	id := h.attach(a)

	// Every response.start past the pending limit is answered with a
	// session.error carrying its long ID, which a non-reading Agent never
	// takes off the stream.
	const starts = 600
	long := strings.Repeat("x", 500)
	for i := range starts {
		a.send(responseStart(id, fmt.Sprint(long, i)))
	}
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(logs.String(), "agent edge full past its deadline") {
		if time.Now().After(deadline) {
			t.Fatalf("no edge disconnect logged; log:\n%s", logs.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if n := h.d.Sessions(); n != 1 {
		t.Fatalf("Sessions() = %d after the edge disconnect, want 1 in its Grace window", n)
	}

	b := open(t, h.agent, resumeHello(&soranav1.SessionResume{SessionId: id, LastSeq: 1}))
	// The resume replays every message after seq 1 in order, including the
	// unfinished Responses the disconnect cancelled, then the Session goes
	// on: a Reaction request, unavailable without assets, is answered
	// after the replay.
	b.send(&soranav1.AgentMessage{SessionId: id, Payload: &soranav1.AgentMessage_ReactionRequest{
		ReactionRequest: &soranav1.ReactionRequest{ReactionId: "end", Kind: "laugh"},
	}})
	want, rejected, cancelled := uint64(2), 0, 0
	for {
		m := b.until(func(m *soranav1.EngineMessage) bool { return m.GetSessionId() == id })
		if m.GetSeq() != want {
			t.Fatalf("replayed seq %d, want %d", m.GetSeq(), want)
		}
		want++
		if m.GetSessionError().GetCode() == soranav1.SessionErrorCode_SESSION_ERROR_CODE_PENDING_LIMIT {
			rejected++
		}
		if m.GetResponseState().GetReason() == soranav1.ResponseEndReason_RESPONSE_END_REASON_AGENT_DISCONNECTED {
			cancelled++
		}
		if m.GetReactionResult().GetReactionId() == "end" {
			break
		}
	}
	if rejected == 0 || cancelled == 0 {
		t.Errorf("replay held %d pending_limit errors and %d agent_disconnected cancellations, want both", rejected, cancelled)
	}
}

// syncBuffer is a log sink safe for concurrent writers.
type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// proxy forwards Unix-socket connections to a target until frozen; a
// frozen proxy keeps the connections open but passes nothing, like a
// dead network path.
type proxy struct {
	path string
	lis  net.Listener
	mu   sync.Mutex
	stop chan struct{}
	wg   sync.WaitGroup
	open []net.Conn
}

func newProxy(t *testing.T, target string) *proxy {
	t.Helper()
	path := filepath.Join(tempDir(t), "proxy.sock")
	lis, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	p := &proxy{path: path, lis: lis, stop: make(chan struct{})}
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		for {
			in, err := lis.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("unix", target)
			if err != nil {
				_ = in.Close()
				continue
			}
			p.mu.Lock()
			p.open = append(p.open, in, out)
			p.mu.Unlock()
			p.wg.Add(2)
			go p.pipe(out, in)
			go p.pipe(in, out)
		}
	}()
	t.Cleanup(p.close)
	return p
}

func (p *proxy) pipe(dst, src net.Conn) {
	defer p.wg.Done()
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		select {
		case <-p.stop:
			return
		default:
		}
		if n > 0 {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			if err != io.EOF {
				_ = dst.Close()
			}
			return
		}
	}
}

// freeze stops forwarding without closing anything.
func (p *proxy) freeze() { close(p.stop) }

func (p *proxy) close() {
	_ = p.lis.Close()
	p.mu.Lock()
	for _, c := range p.open {
		_ = c.Close()
	}
	p.mu.Unlock()
	p.wg.Wait()
}
