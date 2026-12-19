// Package daemon is Sorana's gRPC daemon: it authenticates callers on the
// agent socket, serves the one configured Agent's Connect stream, and
// creates and ends Sessions through CallControl, up to the Session cap.
package daemon

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/status"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/auth"
	"drkr.io/sorana/internal/clock"
	"drkr.io/sorana/internal/config"
	"drkr.io/sorana/internal/core"
	"drkr.io/sorana/internal/inbox"
	"drkr.io/sorana/internal/inference"
	"drkr.io/sorana/internal/models"
	"drkr.io/sorana/internal/session"
	"drkr.io/sorana/internal/telemetry"
	"drkr.io/sorana/internal/testsupport/fake"
	"drkr.io/sorana/internal/usage"
	"drkr.io/sorana/transport"
)

// Options are the daemon's non-config inputs.
type Options struct {
	// Version is reported to the Agent in HelloAck.
	Version string
	// Log defaults to slog.Default().
	Log *slog.Logger
	// Reload, when set, rereads the config on SIGHUP for Daemon.Reload.
	Reload func() (*config.Config, error)
	// Models are the verified local inference files from models.Ensure;
	// nil means none are enabled.
	Models *models.Resolved
	// Telemetry records Session telemetry and daemon metrics; nil records
	// nothing. The caller shuts it down after Serve returns.
	Telemetry *telemetry.Telemetry
	// KeepaliveTime and KeepaliveTimeout are the Agent connection's
	// keepalive: the server pings after KeepaliveTime without activity
	// and drops the connection if no answer comes within
	// KeepaliveTimeout. Defaults 10 s and 5 s; tests shorten them.
	KeepaliveTime, KeepaliveTimeout time.Duration
	// EdgeBound is how many of a Session's messages may wait to be sent
	// to the Agent, and EdgeDeadline how long that edge may stay full
	// before the Session treats its Agent as disconnected. Defaults 256
	// and 10 s; tests shrink them.
	EdgeBound    int
	EdgeDeadline time.Duration
}

// Daemon serves the Agent and CallControl services.
type Daemon struct {
	cfg     *config.Config
	version string
	log     *slog.Logger
	clk     clock.Clock
	eng     *core.Engine
	dir     *auth.Directory
	reload  func() (*config.Config, error)
	// reloadMu serializes Reload.
	reloadMu sync.Mutex

	rejected atomic.Uint64
	sessWG   sync.WaitGroup

	// media holds each Session's transport, for UpdateKeys.
	media mediaTransports

	mu sync.Mutex
	// base is the Serve context; Sessions and Agent streams end with it.
	base     context.Context
	sessions map[string]*session.Session
	// links carry each Session's messages to the Agent, from Attach until
	// the Session ends.
	links map[string]*link
	// starting counts Attach calls holding a cap slot before their Session
	// is in sessions.
	starting int
	agent    *agentConn
	// closed is set once Serve is shutting down; no Session starts after.
	closed bool
	// agentName is the served Agent's Principal; Reload may change it.
	agentName string
	tel       *telemetry.Telemetry
	// fakePCM is the inbound audio of fake:// transports.
	fakePCM []int16
	// keepalive is the Agent connection's server keepalive.
	keepalive keepalive.ServerParameters
	// edge configures each Session's edge to the Agent.
	edge edge
	// usage accounts usage and enforces budgets.
	usage *usage.Ledger
	// matrix answers Matrix calls; nil without Matrix configured.
	matrix *matrixHost
	// health tracks daemon-wide health for the Agent and logs.
	health *healthHook
}

// agentConn is the Agent's active Connect stream.
type agentConn struct {
	out    *inbox.Inbox[outbound]
	cancel context.CancelCauseFunc
	// usageSummary and usageReport: the Agent announced the feature.
	usageSummary, usageReport bool
	// drafts: the Agent announced "drafts"; Sessions started on this
	// connection may offer it Drafts.
	drafts bool
}

// outbound is a message waiting to be sent on an agentConn, with the link
// of the Session it belongs to; nil for connection-level and daemon-wide
// messages.
type outbound struct {
	m *soranav1.EngineMessage
	l *link
	// flushed, if set, marks no message: it is closed once every message
	// queued before it was sent.
	flushed chan struct{}
}

// post queues a message that belongs to no Session's edge: a
// connection-level or daemon-wide message, or a daemon-made
// session.error.
func (c *agentConn) post(m *soranav1.EngineMessage) {
	c.out.Post(inbox.Normal, outbound{m: m})
}

// shutdownGrace bounds how long Serve waits for in-flight calls.
const shutdownGrace = 5 * time.Second

var (
	errReplaced = errors.New("replaced by a newer connection")
	errShutdown = errors.New("daemon shutting down")
)

// New builds a daemon from a validated config. TTS, VAD and turn
// detection are the configured kinds, the latter two on opts.Models; the
// other providers are fakes until their slices land.
func New(cfg *config.Config, opts Options) (*Daemon, error) {
	return newDaemon(cfg, opts, scriptedInput(cfg.Providers.ASR.Script))
}

// scriptedInput turns a fake ASR script into fake input: per entry 200 ms
// of silence, 1 s of speech and 3 s of silence, so each utterance ends a
// Turn before the next starts.
func scriptedInput(script []string) fakeInput {
	if len(script) == 0 {
		return fakeInput{}
	}
	f := &fake.Fixture{}
	for range script {
		f.Silence(200 * time.Millisecond).Speech(time.Second).Silence(3 * time.Second)
	}
	return fakeInput{asr: script, pcm: f.PCM()}
}

// fakeInput scripts the fake providers: the fake ASR's transcripts and
// the inbound 16 kHz audio of fake:// transports. Only tests set it.
type fakeInput struct {
	asr []string
	pcm []int16
}

func newDaemon(cfg *config.Config, opts Options, in fakeInput) (*Daemon, error) {
	if opts.Log == nil {
		opts.Log = slog.Default()
	}
	clk := clock.Real()
	health := newHealthHook()
	ledger, err := newLedger(cfg, clk, opts.Log, opts.Telemetry)
	if err != nil {
		return nil, err
	}
	built := false
	defer func() {
		if !built {
			_ = ledger.Close()
		}
	}()
	timelines, err := newTimelines(cfg, opts.Log)
	if err != nil {
		return nil, err
	}
	asr, synth, err := newProviders(cfg, clk, in.asr, health.post, timelines.Meter(ledger))
	if err != nil {
		return nil, err
	}
	emo, err := newEmotion(cfg, opts.Models, opts.Log)
	if err != nil {
		return nil, err
	}
	inf, err := inference.Build(cfg.Providers, opts.Models, opts.Log)
	if err != nil {
		return nil, err
	}
	opts.Telemetry.SetDegraded(inf.Status.Degraded)
	health.inference(inf.Status)
	eng, err := core.New(core.Config{
		Clock:     clk,
		VAD:       inf.VAD,
		Turn:      inf.Turn,
		Inference: inf.Status,
		ASR:       asr,
		TTS:       synth,
		Telemetry: opts.Telemetry,
		Emotion:   emo,
		Reactions: loadReactions(cfg, synth, opts.Log),
		Prosody:   cfg.Acoustic.Prosody,
		Timelines: timelines,
		Usage:     ledger,
		Speculation: session.Speculation{
			Enabled:            cfg.Speculation.Enabled,
			MaxDrafts:          cfg.Speculation.MaxDrafts,
			MaxDiscardedDrafts: cfg.Speculation.MaxDiscardedDrafts,
			MaxDraftsPerTurn:   cfg.Speculation.MaxDraftsPerTurn,
			PLow:               cfg.Speculation.PLow,
			Presynthesize:      cfg.Speculation.Presynthesize,
			PresynthesizeCap:   cfg.Speculation.PresynthesizeCap,
		},
		Scheduling: session.Scheduling{
			MaxPending: cfg.Sessions.MaxPending,
			MaxText:    cfg.Sessions.MaxText,
			Grace:      cfg.Sessions.Grace,
		},
	})
	if err != nil {
		return nil, err
	}
	dir := auth.NewDirectory(map[string]string{
		soranav1.Agent_ServiceDesc.ServiceName:       config.ScopeAgent,
		soranav1.CallControl_ServiceDesc.ServiceName: config.ScopeCallControl,
	})
	ids, err := identities(cfg)
	if err != nil {
		return nil, err
	}
	dir.Set(ids)
	logStartup(opts.Log, cfg, emo != nil)
	d := &Daemon{
		cfg:       cfg,
		version:   opts.Version,
		log:       opts.Log,
		clk:       clk,
		eng:       eng,
		dir:       dir,
		reload:    opts.Reload,
		sessions:  map[string]*session.Session{},
		links:     map[string]*link{},
		agentName: cfg.Agent,
		tel:       opts.Telemetry,
		fakePCM:   in.pcm,
		keepalive: keepalive.ServerParameters{
			Time:    cmp.Or(opts.KeepaliveTime, 10*time.Second),
			Timeout: cmp.Or(opts.KeepaliveTimeout, 5*time.Second),
		},
		edge: edge{
			bound:    cmp.Or(opts.EdgeBound, defaultEdgeBound),
			deadline: cmp.Or(opts.EdgeDeadline, defaultEdgeDeadline),
			clk:      clk,
			log:      opts.Log,
		},
		usage:  ledger,
		health: health,
	}
	health.d.Store(d)
	if err := d.newMatrix(); err != nil {
		return nil, err
	}
	built = true
	return d, nil
}

// sleeper blocks for d on clk, or until ctx is done.
func sleeper(clk clock.Clock) func(context.Context, time.Duration) error {
	return func(ctx context.Context, d time.Duration) error {
		done := make(chan struct{})
		t := clk.AfterFunc(d, func() { close(done) })
		select {
		case <-done:
			return nil
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		}
	}
}

// Rejections returns how many Attach calls the Session cap has refused.
func (d *Daemon) Rejections() uint64 { return d.rejected.Load() }

// Sessions returns the number of running Sessions.
func (d *Daemon) Sessions() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.sessions)
}

// Serve serves the listeners from Listen until ctx is done, then ends
// every Session and Agent stream and returns once they are gone. It closes
// the listeners. Unix-socket callers are identified by peer UID; every
// other connection must complete mutual TLS 1.3.
func (d *Daemon) Serve(ctx context.Context, lis ...net.Listener) error {
	// base outlives ctx until the orderly shutdown is done or its
	// deadline passes.
	base, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	d.mu.Lock()
	d.base = base
	d.mu.Unlock()

	srv := grpc.NewServer(
		grpc.Creds(d.dir.Credentials()),
		grpc.ChainUnaryInterceptor(d.dir.UnaryInterceptor),
		grpc.ChainStreamInterceptor(d.dir.StreamInterceptor),
		grpc.KeepaliveParams(d.keepalive),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: 10 * time.Second, PermitWithoutStream: true}),
	)
	soranav1.RegisterAgentServer(srv, agentService{d: d})
	soranav1.RegisterCallControlServer(srv, callControlService{d: d})

	stopReload := d.watchReload(ctx)
	defer stopReload()
	d.summarizeUsage(ctx)
	matrixCtx, stopMatrix := context.WithCancel(base)
	defer stopMatrix()
	matrixDone := d.runMatrix(matrixCtx)
	served := make(chan error, len(lis))
	for _, l := range lis {
		go func() { served <- srv.Serve(l) }()
	}
	var err error
	select {
	case <-ctx.Done():
	case err = <-served:
	}
	d.shutdown(base, cancel, stopMatrix, matrixDone)
	// Cancelling base ends every Agent stream, so a graceful stop only
	// waits for in-flight calls; a stream still waiting for its Hello is
	// cut after shutdownGrace.
	cancel()
	t := d.clk.AfterFunc(shutdownGrace, srv.Stop)
	srv.GracefulStop()
	t.Stop()
	d.sessWG.Wait()
	<-matrixDone
	if cerr := d.usage.Close(); cerr != nil {
		d.log.Error("usage state file write failed", "err", cerr)
	}
	return err
}

// fromAgent routes an Agent message from c to its Session. A message for
// a Session that does not exist is answered with session.error.
func (d *Daemon) fromAgent(c *agentConn, m *soranav1.AgentMessage) {
	if dial := m.GetCallDial(); dial != nil {
		d.dial(c, dial)
		return
	}
	id := m.GetSessionId()
	if id == "" {
		return // connection-level; a repeated Hello is ignored
	}
	if d.matrix != nil && d.matrix.answer(id, m) {
		return
	}
	d.mu.Lock()
	s := d.sessions[id]
	d.mu.Unlock()
	if s == nil {
		d.log.Debug("agent message for unknown session", "session", id)
		c.post(sessionError(id, soranav1.SessionErrorCode_SESSION_ERROR_CODE_SESSION_UNKNOWN, "no such session"))
		return
	}
	if m.GetUsageReport() != nil && !c.usageReport {
		return // the Agent did not announce usage.report
	}
	s.Send(m)
}

type agentService struct {
	soranav1.UnimplementedAgentServer
	d *Daemon
}

// Connect serves the Agent's multiplexed stream. A new stream from the
// Agent replaces the old one.
func (a agentService) Connect(stream grpc.BidiStreamingServer[soranav1.AgentMessage, soranav1.EngineMessage]) error {
	d := a.d
	p, _ := auth.FromContext(stream.Context())
	if err := d.servesAgent(p.Name); err != nil {
		return err
	}
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	hello := first.GetHello()
	if hello == nil {
		return status.Error(codes.InvalidArgument, "the first message must be hello")
	}
	if len(hello.GetResume()) > 0 && !resumeNegotiated(hello) {
		return status.Error(codes.InvalidArgument, "hello.resume needs the resume feature")
	}
	if err := stream.Send(&soranav1.EngineMessage{Payload: &soranav1.EngineMessage_HelloAck{
		HelloAck: &soranav1.HelloAck{Features: d.features(), ServerVersion: d.version},
	}}); err != nil {
		return err
	}

	d.mu.Lock()
	base := d.base
	d.mu.Unlock()
	ctx, cancel := context.WithCancelCause(stream.Context())
	defer cancel(nil)
	stop := context.AfterFunc(base, func() { cancel(errShutdown) })
	defer stop()

	c := &agentConn{out: inbox.New[outbound](nil), cancel: cancel,
		usageSummary: negotiated(hello, featureUsageSummary), usageReport: negotiated(hello, featureUsageReport),
		drafts: negotiated(hello, featureDrafts)}
	d.mu.Lock()
	if p.Name != d.agentName {
		// A Reload changed the Agent during the Hello exchange.
		err := notServedAgent(d.agentName, p.Name)
		d.mu.Unlock()
		return err
	}
	old := d.agent
	d.agent = c
	d.takeOver(old, c, hello)
	d.mu.Unlock()
	d.health.replay(c)
	if old != nil {
		old.cancel(errReplaced)
	}
	if d.matrix != nil {
		defer d.matrix.lose(c)
	}
	defer func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.agent != c {
			return // replaced: the new connection took the Sessions
		}
		d.agent = nil
		if errors.Is(context.Cause(ctx), errShutdown) {
			return // the Sessions end with the daemon
		}
		for _, l := range d.links {
			l.lose(c)
		}
	}()

	go func() {
		for {
			m, err := stream.Recv()
			if err != nil {
				cancel(err)
				return
			}
			d.fromAgent(c, m)
		}
	}()
	// Sends run off the handler: a Send blocked by an Agent that does not
	// read must not keep the handler from returning when the connection
	// is replaced or the daemon stops; returning ends the stream, which
	// fails the blocked Send.
	go c.out.Serve(ctx, func(o outbound) {
		if o.flushed != nil {
			close(o.flushed)
			return
		}
		if c.withheld(o.m) {
			if o.l != nil {
				o.l.sent(c)
			}
			return
		}
		if err := stream.Send(o.m); err != nil {
			cancel(err)
			return
		}
		if o.l != nil {
			o.l.sent(c)
		}
	})
	<-ctx.Done()

	switch err := context.Cause(ctx); {
	case errors.Is(err, io.EOF):
		return nil
	case errors.Is(err, errReplaced):
		return status.Error(codes.Aborted, err.Error())
	case errors.Is(err, errShutdown):
		return status.Error(codes.Unavailable, err.Error())
	default:
		return err
	}
}

type callControlService struct {
	soranav1.UnimplementedCallControlServer
	d *Daemon
}

// Attach creates a Session for a Join descriptor, within the Session cap.
func (s callControlService) Attach(_ context.Context, req *soranav1.AttachRequest) (*soranav1.AttachResponse, error) {
	d := s.d
	r := &roster{}
	tp, err := d.transportFor(req.GetJoinDescriptor(), r)
	if err != nil {
		return nil, err
	}
	id := rand.Text()
	if _, err := d.startSession(core.SessionConfig{
		ID:        id,
		Metadata:  req.GetMetadata(),
		Transport: tp,
	}, r); err != nil {
		return nil, err
	}
	return &soranav1.AttachResponse{SessionId: id}, nil
}

// Detach ends a Session and returns once it has stopped.
func (s callControlService) Detach(_ context.Context, req *soranav1.DetachRequest) (*soranav1.DetachResponse, error) {
	d := s.d
	id := req.GetSessionId()
	d.mu.Lock()
	sess := d.sessions[id]
	delete(d.sessions, id)
	d.mu.Unlock()
	if sess == nil {
		return nil, status.Errorf(codes.NotFound, "no session %q", id)
	}
	// The orderly end: session.state ending, open Responses cancelled
	// with their Delivery reports, then the Session stops.
	sess.End(soranav1.SessionStateReason_SESSION_STATE_REASON_DETACHED)
	if err := sess.Wait(); err != nil {
		d.log.Error("session failed", "session", id, "err", err)
	}
	d.log.Info("session detached", "session", id)
	return &soranav1.DetachResponse{}, nil
}

// transportFor validates a Join descriptor and builds its transport:
// LiveKit for ws(s):// and http(s):// endpoints, the fake transport for
// fake:// ones. The descriptor holds secrets and is never logged.
// Participant events go to r.
func (d *Daemon) transportFor(jd *soranav1.JoinDescriptor, r *roster) (transport.Transport, error) {
	if jd == nil {
		return nil, status.Error(codes.InvalidArgument, "join_descriptor is required")
	}
	switch jd.GetEncryptionMode() {
	case soranav1.EncryptionMode_ENCRYPTION_MODE_NONE:
	case soranav1.EncryptionMode_ENCRYPTION_MODE_GCM:
		if len(jd.GetKeys()) == 0 {
			return nil, status.Error(codes.InvalidArgument, "join_descriptor.keys are required with GCM encryption")
		}
	default:
		return nil, status.Error(codes.InvalidArgument, "join_descriptor.encryption_mode must be set")
	}
	if len(jd.GetEndpoints()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "join_descriptor.endpoints is empty")
	}
	fakes := 0
	for i, ep := range jd.GetEndpoints() {
		if ep.GetPurpose() == soranav1.EndpointPurpose_ENDPOINT_PURPOSE_UNSPECIFIED {
			return nil, status.Errorf(codes.InvalidArgument, "join_descriptor.endpoints[%d].purpose must be set", i)
		}
		u, err := url.Parse(ep.GetUrl())
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "join_descriptor.endpoints[%d].url is not a URL", i)
		}
		switch u.Scheme {
		case "fake":
			fakes++
		case "ws", "wss", "http", "https":
		default:
			return nil, status.Errorf(codes.Unimplemented, "join_descriptor.endpoints[%d]: transport %q is not available", i, u.Scheme)
		}
	}
	switch fakes {
	case 0:
		return d.livekitTransport(jd, r)
	case len(jd.GetEndpoints()):
		return fake.NewTransport(d.clk, d.fakePCM), nil
	default:
		return nil, status.Error(codes.InvalidArgument, "join_descriptor.endpoints mix fake:// and LiveKit endpoints")
	}
}
