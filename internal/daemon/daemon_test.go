package daemon_test

import (
	"context"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"testing"

	"go.uber.org/goleak"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/config"
	"drkr.io/sorana/internal/daemon"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

// harness is a daemon serving on a temp Unix socket and a client of it.
type harness struct {
	t      *testing.T
	d      *daemon.Daemon
	sock   string
	conn   *grpc.ClientConn
	agent  soranav1.AgentClient
	calls  soranav1.CallControlClient
	cancel context.CancelFunc
	served chan error
}

// tempDir returns a directory short enough for a Unix socket path.
func tempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "sorana")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// start serves a config whose only Principal, "tester", maps uid to
// scopes.
func start(t *testing.T, uid int, scopes string) *harness {
	t.Helper()
	sock := filepath.Join(tempDir(t), "run", "agent.sock")
	cfg, err := config.Parse(fmt.Appendf(nil, `
socket: {path: %s}
agent: tester
principals:
  - {name: tester, unix_uid: %d, scopes: %s}
providers:
  asr: {kind: fake}
  tts: {kind: fake, sample_rate: 48000}
`, sock, uid, scopes))
	if err != nil {
		t.Fatal(err)
	}
	h, _ := serve(t, cfg, daemon.Options{Version: "1.2.3"})
	return h
}

// serve runs a daemon for cfg with a client on its socket, and returns
// its listeners' addresses.
func serve(t *testing.T, cfg *config.Config, opts daemon.Options) (*harness, []net.Addr) {
	t.Helper()
	d, err := daemon.New(cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	return serveDaemon(t, cfg, d)
}

// serveDaemon runs d, built from cfg, with a client on its socket.
func serveDaemon(t *testing.T, cfg *config.Config, d *daemon.Daemon) (*harness, []net.Addr) {
	t.Helper()
	lis, err := daemon.Listen(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var addrs []net.Addr
	for _, l := range lis {
		addrs = append(addrs, l.Addr())
	}
	sock := cfg.Socket.Path
	ctx, cancel := context.WithCancel(context.Background())
	h := &harness{t: t, d: d, sock: sock, cancel: cancel, served: make(chan error, 1)}
	go func() { h.served <- d.Serve(ctx, lis...) }()

	h.conn, err = grpc.NewClient("unix://"+sock, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	h.agent = soranav1.NewAgentClient(h.conn)
	h.calls = soranav1.NewCallControlClient(h.conn)
	t.Cleanup(func() { _ = h.conn.Close() })
	t.Cleanup(h.stop)
	return h, addrs
}

// stop shuts the daemon down and checks it ended every Session.
func (h *harness) stop() {
	if h.cancel == nil {
		return
	}
	h.cancel()
	h.cancel = nil
	if err := <-h.served; err != nil {
		h.t.Errorf("Serve: %v", err)
	}
	if n := h.d.Sessions(); n != 0 {
		h.t.Errorf("%d Sessions left after shutdown", n)
	}
}

// connect opens the Agent stream and completes the Hello exchange.
func (h *harness) connect(ctx context.Context) soranav1.Agent_ConnectClient {
	h.t.Helper()
	return connect(ctx, h.t, h.agent)
}

// connect opens an Agent stream on c and completes the Hello exchange.
func connect(ctx context.Context, t *testing.T, c soranav1.AgentClient) soranav1.Agent_ConnectClient {
	t.Helper()
	s, err := c.Connect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Send(&soranav1.AgentMessage{Payload: &soranav1.AgentMessage_Hello{Hello: &soranav1.Hello{ClientName: "test"}}}); err != nil {
		t.Fatal(err)
	}
	m, err := s.Recv()
	if err != nil {
		t.Fatal(err)
	}
	if got := m.GetHelloAck().GetServerVersion(); got != "1.2.3" {
		t.Fatalf("first message %v, want HelloAck with server_version 1.2.3", m)
	}
	return s
}

// recvErr receives on s until the stream ends and returns why;
// daemon-wide messages such as engine_health may come first.
func recvErr(s soranav1.Agent_ConnectClient) error {
	for {
		if _, err := s.Recv(); err != nil {
			return err
		}
	}
}

func fakeJoin() *soranav1.AttachRequest {
	return &soranav1.AttachRequest{JoinDescriptor: &soranav1.JoinDescriptor{
		Endpoints: []*soranav1.Endpoint{
			{Url: "fake://sfu", Credentials: "token", Purpose: soranav1.EndpointPurpose_ENDPOINT_PURPOSE_PUBLISH},
			{Url: "fake://sfu", Credentials: "token", Purpose: soranav1.EndpointPurpose_ENDPOINT_PURPOSE_SUBSCRIBE},
		},
		EncryptionMode: soranav1.EncryptionMode_ENCRYPTION_MODE_NONE,
	}}
}

func wantCode(t *testing.T, err error, want codes.Code) {
	t.Helper()
	if got := status.Code(err); got != want {
		t.Fatalf("err = %v, want code %v", err, want)
	}
}

func TestSocketPermissions(t *testing.T) {
	h := start(t, os.Getuid(), "[agent, call-control]")
	for path, want := range map[string]fs.FileMode{filepath.Dir(h.sock): 0o700, h.sock: 0o600} {
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := fi.Mode().Perm(); got != want {
			t.Errorf("%s mode %v, want %v", path, got, want)
		}
	}
}

func TestUnknownUIDIsRefused(t *testing.T) {
	// The config maps another UID, so this process is unknown.
	h := start(t, os.Getuid()+1, "[agent, call-control]")
	ctx := t.Context()

	_, err := h.calls.Attach(ctx, fakeJoin())
	wantCode(t, err, codes.Unauthenticated)

	s, err := h.agent.Connect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.Recv()
	wantCode(t, err, codes.Unauthenticated)
}

func TestScopeIsRequired(t *testing.T) {
	h := start(t, os.Getuid(), "[agent]")
	_, err := h.calls.Attach(t.Context(), fakeJoin())
	wantCode(t, err, codes.PermissionDenied)
}

func TestSessionCapAndDetach(t *testing.T) {
	h := start(t, os.Getuid(), "[agent, call-control]")
	ctx := t.Context()

	_, err := h.calls.Attach(ctx, fakeJoin())
	wantCode(t, err, codes.FailedPrecondition) // no Agent connected yet

	h.connect(ctx)
	var ids []string
	for range config.DefaultMaxSessions {
		r, err := h.calls.Attach(ctx, fakeJoin())
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, r.GetSessionId())
	}
	_, err = h.calls.Attach(ctx, fakeJoin())
	wantCode(t, err, codes.ResourceExhausted)
	if got := h.d.Rejections(); got != 1 {
		t.Errorf("Rejections() = %d, want 1", got)
	}
	if got := h.d.Sessions(); got != config.DefaultMaxSessions {
		t.Errorf("Sessions() = %d, want %d", got, config.DefaultMaxSessions)
	}

	if _, err := h.calls.Detach(ctx, &soranav1.DetachRequest{SessionId: ids[0]}); err != nil {
		t.Fatal(err)
	}
	if got := h.d.Sessions(); got != config.DefaultMaxSessions-1 {
		t.Errorf("after Detach, Sessions() = %d, want %d", got, config.DefaultMaxSessions-1)
	}
	_, err = h.calls.Detach(ctx, &soranav1.DetachRequest{SessionId: ids[0]})
	wantCode(t, err, codes.NotFound)

	// The freed slot takes a new Session.
	if _, err := h.calls.Attach(ctx, fakeJoin()); err != nil {
		t.Fatalf("Attach after Detach: %v", err)
	}
}

func TestAttachValidatesJoinDescriptor(t *testing.T) {
	h := start(t, os.Getuid(), "[agent, call-control]")
	ctx := t.Context()
	h.connect(ctx)

	unspecified := fakeJoin()
	unspecified.JoinDescriptor.EncryptionMode = soranav1.EncryptionMode_ENCRYPTION_MODE_UNSPECIFIED
	_, err := h.calls.Attach(ctx, unspecified)
	wantCode(t, err, codes.InvalidArgument)

	// A LiveKit endpoint whose credentials are not an access token.
	livekit := fakeJoin()
	livekit.JoinDescriptor.Endpoints[0].Url = "wss://sfu.example.org"
	_, err = h.calls.Attach(ctx, livekit)
	wantCode(t, err, codes.InvalidArgument)

	mixed := fakeJoin()
	mixed.JoinDescriptor.Endpoints = append(mixed.JoinDescriptor.Endpoints, &soranav1.Endpoint{
		Url:     "wss://sfu.example.org",
		Purpose: soranav1.EndpointPurpose_ENDPOINT_PURPOSE_SUBSCRIBE,
	})
	_, err = h.calls.Attach(ctx, mixed)
	wantCode(t, err, codes.InvalidArgument)

	sip := fakeJoin()
	sip.JoinDescriptor.Endpoints[0].Url = "sip://pbx.example.org"
	_, err = h.calls.Attach(ctx, sip)
	wantCode(t, err, codes.Unimplemented)

	if n := h.d.Sessions(); n != 0 {
		t.Errorf("Sessions() = %d after rejected Attaches", n)
	}
}

func TestUpdateKeys(t *testing.T) {
	h := start(t, os.Getuid(), "[agent, call-control]")
	ctx := t.Context()
	h.connect(ctx)

	_, err := h.calls.UpdateKeys(ctx, &soranav1.UpdateKeysRequest{SessionId: "nope"})
	wantCode(t, err, codes.NotFound)

	r, err := h.calls.Attach(ctx, fakeJoin())
	if err != nil {
		t.Fatal(err)
	}
	// The fake transport has no media keys.
	_, err = h.calls.UpdateKeys(ctx, &soranav1.UpdateKeysRequest{SessionId: r.GetSessionId()})
	wantCode(t, err, codes.FailedPrecondition)

	if _, err := h.calls.Detach(ctx, &soranav1.DetachRequest{SessionId: r.GetSessionId()}); err != nil {
		t.Fatal(err)
	}
	_, err = h.calls.UpdateKeys(ctx, &soranav1.UpdateKeysRequest{SessionId: r.GetSessionId()})
	wantCode(t, err, codes.NotFound)
}

func TestNewAgentStreamReplacesOld(t *testing.T) {
	h := start(t, os.Getuid(), "[agent, call-control]")
	ctx := t.Context()
	old := h.connect(ctx)
	h.connect(ctx)
	wantCode(t, recvErr(old), codes.Aborted)
}

func TestShutdownEndsAgentStream(t *testing.T) {
	h := start(t, os.Getuid(), "[agent, call-control]")
	ctx := t.Context()
	s := h.connect(ctx)
	if _, err := h.calls.Attach(ctx, fakeJoin()); err != nil {
		t.Fatal(err)
	}
	h.stop()
	var err error
	for err == nil { // session.started and other messages may come first
		_, err = s.Recv()
	}
	wantCode(t, err, codes.Unavailable)
	if msg := status.Convert(err).Message(); msg != "daemon shutting down" {
		t.Errorf("status message %q, want the daemon's shutdown", msg)
	}
}
