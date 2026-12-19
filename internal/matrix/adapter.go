package matrix

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/crypto"
	"maunium.net/go/mautrix/crypto/cryptohelper"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/clock"
	"drkr.io/sorana/internal/config"
	"drkr.io/sorana/internal/inbox"
	"drkr.io/sorana/internal/telemetry"
	"drkr.io/sorana/internal/transport/livekit"
)

// Host is the daemon side of the adapter: it offers calls to the Agent
// and runs their Sessions.
type Host interface {
	// Ring offers an incoming call to the Agent. answer is called at most
	// once, from any goroutine: on call.accept, call.reject, the ring
	// timeout, or at once when no Agent can answer. withdraw ends the
	// ring because the caller gave up; answer is then never called.
	Ring(r Ring, answer func(Answer)) (withdraw func())
	// Attach starts the accepted call's Session on its media. If it
	// fails, the host tells the Agent the call ended.
	Attach(ctx context.Context, a Attach) (Call, error)
	// Abandon tells the Agent that an accepted or dialled call ended for
	// reason before its Session could start.
	Abandon(sessionID string, reason soranav1.SessionStateReason)
}

// Ring is an incoming call offered to the Agent.
type Ring struct {
	// Caller is the caller's Matrix user ID.
	Caller string
	// Metadata is the call's opaque metadata for the Agent.
	Metadata map[string]string
	// Timeout is how long the Agent has to answer.
	Timeout time.Duration
}

// Answer is the Agent's answer to a Ring.
type Answer struct {
	Accepted bool
	// SessionID and Language are set when Accepted.
	SessionID, Language string
}

// Attach describes an accepted call's Session.
type Attach struct {
	SessionID, Language string
	// Caller is the caller's Matrix user ID, the Session's Participant.
	Caller   string
	Metadata map[string]string
	// Endpoints are the LiveKit endpoints; every token names Sorana's
	// one identity in the call.
	Endpoints []livekit.Endpoint
	// Encrypted: the call uses end-to-end media encryption, with keys set
	// through Call.
	Encrypted bool
	// User maps a LiveKit identity in the call to its Matrix user ID, ""
	// when unknown. Identities of Self, the assistant's own user, are not
	// participants. It is safe for concurrent use.
	User func(identity string) string
	Self string
}

// Call is a running Session of a Matrix call.
type Call interface {
	// InstallLocalKey, ActivateLocalKey, SetRemoteKey and
	// ForgetParticipant manage the call's media keys; see
	// livekit.Transport.
	InstallLocalKey(index uint32, secret []byte) error
	ActivateLocalKey(index uint32) error
	SetRemoteKey(identity string, index uint32, secret []byte) error
	ForgetParticipant(identity string)
	// KeyRejected reports a dropped media key of a participant's device
	// to the Agent.
	KeyRejected(participant, device string, reason soranav1.MediaKeyRejectedReason)
	// End ends the Session because the call ended.
	End(reason soranav1.SessionStateReason)
	// Done is closed once the Session has ended, for any reason.
	Done() <-chan struct{}
}

// Options configure an Adapter.
type Options struct {
	Config *config.Matrix
	Host   Host
	// Clock times rings, membership renewal and key rotation.
	Clock clock.Clock
	// Log defaults to slog.Default(). Matrix user and room IDs are logged
	// as telemetry.Identifier, never keys or tokens.
	Log *slog.Logger
	// HTTPClient is the client for homeserver requests; nil uses
	// mautrix's default.
	HTTPClient *http.Client
	// FociRootCAs, if set, replaces the system roots for remote foci;
	// tests use it.
	FociRootCAs *x509.CertPool
	// SyncHealth, if set, is called with the error each time a /sync
	// fails, and with nil on the first successful sync after a failure.
	// It is called from the sync goroutine and must not block.
	SyncHealth func(err error)
}

// healthSyncer reports /sync failures and recovery to Options.SyncHealth,
// keeping the default syncer's retry decision.
type healthSyncer struct {
	*mautrix.DefaultSyncer
	report func(error)
	failed atomic.Bool
}

func (s *healthSyncer) OnFailedSync(res *mautrix.RespSync, err error) (time.Duration, error) {
	s.failed.Store(true)
	s.report(err)
	return s.DefaultSyncer.OnFailedSync(res, err)
}

// synced reports recovery after a failed /sync.
func (s *healthSyncer) synced(context.Context, *mautrix.RespSync, string) bool {
	if s.failed.Swap(false) {
		s.report(nil)
	}
	return true
}

// Timing of Sorana's own membership and media keys.
const (
	// leaveDelay is the delayed leave event's delay (MSC4140), restarted
	// every restartEvery while the call runs.
	leaveDelay   = 30 * time.Second
	restartEvery = 10 * time.Second
	// Without delayed events the membership expires after ownExpiry and
	// is renewed every renewEvery.
	ownExpiry  = time.Hour
	renewEvery = 30 * time.Minute
	// keyDelay is how long a new key is distributed before it is used;
	// keyShareWindow is how young a key may be to be shared with a joiner
	// instead of rotating.
	keyDelay       = time.Second
	keyShareWindow = 10 * time.Second
	// requestTimeout bounds each homeserver request the loop makes.
	requestTimeout = 15 * time.Second
)

// Unstable features that change how Sorana writes its membership.
const (
	featureSticky  = "org.matrix.msc4354"
	featureDelayed = "org.matrix.msc4140"
)

// Adapter is the Matrix adapter: one device of the assistant's user that
// answers MatrixRTC calls from allow-listed users and attaches them as
// Sessions. One loop goroutine owns every call; the sync goroutine and
// timers only post to it.
type Adapter struct {
	o     Options
	log   *slog.Logger
	clk   clock.Clock
	guard *Guard
	creds *Credentials

	allowUsers map[id.UserID]bool
	allowRooms map[id.RoomID]bool

	cli  *mautrix.Client
	ch   *cryptohelper.CryptoHelper
	mach *crypto.OlmMachine
	loop *inbox.Inbox[func()]

	// ctx is Run's context; bg tracks goroutines the loop starts.
	ctx context.Context
	bg  sync.WaitGroup
	// stopped is closed once Run returns.
	stopped chan struct{}

	// Loop state.
	sticky, delayed bool
	own             []focus
	// dialFoci are the transports for our media on outbound calls, found
	// at the first dial.
	dialFoci []focus
	calls    map[callKey]*call
	// held are media keys from devices with no membership yet.
	held map[id.RoomID][]heldKey
	// closing: Run is returning; no new Session starts.
	closing bool
}

// New reads the device's credentials. Run connects.
func New(o Options) (*Adapter, error) {
	if o.Config == nil || o.Host == nil || o.Clock == nil {
		return nil, errors.New("matrix: Config, Host and Clock are required")
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	creds, err := ReadCredentials(o.Config.CredentialsPath())
	if err != nil {
		return nil, fmt.Errorf("matrix: %w (run `sorana matrix login` first)", err)
	}
	if string(creds.UserID) != o.Config.UserID {
		return nil, fmt.Errorf("matrix: the credentials are for %s, not the configured user", creds)
	}
	guard, err := NewGuard(GuardConfig{
		Domains: o.Config.Foci.Domains, PrivateNetworks: o.Config.Foci.PrivateNetworks, RootCAs: o.FociRootCAs,
	})
	if err != nil {
		return nil, err
	}
	a := &Adapter{
		o: o, log: o.Log.With("component", "matrix"), clk: o.Clock, guard: guard, creds: creds,
		allowUsers: map[id.UserID]bool{}, allowRooms: map[id.RoomID]bool{},
		loop:    inbox.New[func()](nil),
		stopped: make(chan struct{}),
		calls:   map[callKey]*call{},
		held:    map[id.RoomID][]heldKey{},
	}
	for _, u := range o.Config.AllowUsers {
		a.allowUsers[id.UserID(u)] = true
	}
	for _, r := range o.Config.AllowRooms {
		a.allowRooms[id.RoomID(r)] = true
	}
	return a, nil
}

// Run connects the device and answers calls until ctx is done or the
// homeserver rejects the device, then leaves every call.
func (a *Adapter) Run(ctx context.Context) (err error) {
	defer close(a.stopped)
	a.ctx = ctx
	cli, err := mautrix.NewClient(a.creds.Homeserver, a.creds.UserID, a.creds.AccessToken)
	if err != nil {
		return fmt.Errorf("matrix: %w", err)
	}
	cli.DeviceID = a.creds.DeviceID
	if a.o.HTTPClient != nil {
		cli.Client = a.o.HTTPClient
	}
	syncer := mautrix.NewDefaultSyncer()
	cli.Syncer = syncer
	if a.o.SyncHealth != nil {
		hs := &healthSyncer{DefaultSyncer: syncer, report: a.o.SyncHealth}
		syncer.OnSync(hs.synced)
		cli.Syncer = hs
	}
	// mautrix parses some MatrixRTC types into structs; events it cannot
	// parse are still read here, from their raw content.
	parseErr := syncer.ParseErrorHandler
	syncer.ParseErrorHandler = func(evt *event.Event, err error) bool {
		return callEventType(evt.Type.Type) || parseErr(evt, err)
	}
	// Media keys arrive as Olm-encrypted to-device events, which the
	// crypto helper would decrypt and drop: take them first.
	syncer.OnSync(a.takeToDevice)
	db, err := OpenStore(a.o.Config.CryptoStorePath())
	if err != nil {
		return err
	}
	ch, err := cryptohelper.NewCryptoHelper(cli, a.creds.PickleKey, db)
	if err != nil {
		return errors.Join(fmt.Errorf("matrix: crypto store: %w", err), db.Close())
	}
	defer func() { err = errors.Join(err, ch.Close()) }()
	if err := ch.Init(ctx); err != nil {
		return fmt.Errorf("matrix: crypto store: %w", err)
	}
	cli.Crypto = ch
	a.cli, a.ch, a.mach = cli, ch, ch.Machine()

	if v, err := cli.Versions(ctx); err != nil {
		return fmt.Errorf("matrix: versions: %w", err)
	} else {
		a.sticky = v.UnstableFeatures[featureSticky]
		a.delayed = v.UnstableFeatures[featureDelayed]
	}
	a.own = ownTransports(ctx, cli)
	for _, t := range []event.Type{typeCallMember, typeRTCMember, typeRTCMemberUnstable} {
		syncer.OnEventType(t, a.onMemberEvent)
	}
	for _, t := range []event.Type{typeRTCNotification, typeCallNotify} {
		syncer.OnEventType(t, a.onRingEvent)
	}
	syncer.OnEventType(typeRTCDecline, a.onDeclineEvent)
	a.log.Info("matrix adapter running", "sticky_membership", a.sticky, "delayed_leave", a.delayed)

	loopCtx, stopLoop := context.WithCancel(context.WithoutCancel(ctx))
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		a.loop.Serve(loopCtx, func(f func()) { f() })
	}()
	err = cli.SyncWithContext(ctx)
	if errors.Is(err, context.Canceled) && ctx.Err() != nil {
		err = nil
	}
	// Leave every call, then stop the loop once nothing more is posted.
	left := make(chan struct{})
	a.post(func() {
		a.shutdown()
		close(left)
	})
	<-left
	a.bg.Wait()
	stopLoop()
	<-loopDone
	if err != nil {
		return fmt.Errorf("matrix: sync: %w", err)
	}
	return nil
}

// post runs f on the loop.
func (a *Adapter) post(f func()) { a.loop.Post(inbox.Normal, f) }

// after runs f on the loop once d has elapsed on the clock.
func (a *Adapter) after(d time.Duration, f func()) clock.Timer {
	return a.clk.AfterFunc(d, func() { a.post(f) })
}

// request is a context for one homeserver request from the loop.
func (a *Adapter) request() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(a.ctx), requestTimeout)
}

// takeToDevice handles media key to-device events before the crypto
// helper sees the sync: encrypted events are decrypted here, media keys
// among them handled and the rest left to the machine as usual.
func (a *Adapter) takeToDevice(ctx context.Context, resp *mautrix.RespSync, _ string) bool {
	kept := resp.ToDevice.Events[:0]
	for _, evt := range resp.ToDevice.Events {
		switch evt.Type.Type {
		case typeKeys.Type, typeKeysLegacy.Type:
			// A media key sent in the clear is never accepted.
			t := event.Type{Type: evt.Type.Type, Class: event.ToDeviceEventType}
			rk, err := parseKey(t, evt.Content.VeryRaw)
			if err == nil {
				sender := evt.Sender
				a.post(func() { a.onKey(sender, nil, t, rk, false) })
			}
			continue
		case event.ToDeviceEncrypted.Type:
		default:
			kept = append(kept, evt)
			continue
		}
		evt.Type.Class = event.ToDeviceEventType
		if err := evt.Content.ParseRaw(evt.Type); err != nil {
			continue
		}
		dec := a.mach.HandleEncryptedEvent(ctx, evt)
		if dec == nil {
			continue
		}
		switch dec.Type.Type {
		case typeKeys.Type, typeKeysLegacy.Type:
			t := event.Type{Type: dec.Type.Type, Class: event.ToDeviceEventType}
			rk, err := parseKey(t, dec.Content.VeryRaw)
			if err != nil {
				a.log.Debug("malformed media key event", "err", err)
				continue
			}
			sender, dev := dec.Sender, dec.SenderDevice
			a.post(func() { a.onKey(sender, dev, t, rk, true) })
		}
	}
	resp.ToDevice.Events = kept
	return true
}

func (a *Adapter) onMemberEvent(_ context.Context, evt *event.Event) {
	var (
		m   membership
		err error
	)
	if evt.Type.Type == typeCallMember.Type {
		if evt.StateKey == nil {
			return
		}
		m, err = parseLegacyMember(evt)
	} else {
		m, err = parseStickyMember(evt)
	}
	if err != nil {
		a.log.Debug("ignoring malformed call membership", "room", telemetry.Identifier(evt.RoomID), "err", err)
		return
	}
	a.post(func() { a.onMembership(m) })
}

func (a *Adapter) onRingEvent(_ context.Context, evt *event.Event) {
	r, ok := parseRing(evt, a.cli.UserID, a.clk.Now())
	if !ok {
		return
	}
	a.post(func() { a.onRing(r) })
}

func (a *Adapter) onDeclineEvent(_ context.Context, evt *event.Event) {
	ref, ok := parseDecline(evt)
	if !ok {
		return
	}
	room, sender := evt.RoomID, evt.Sender
	a.post(func() { a.onDecline(room, sender, ref) })
}
