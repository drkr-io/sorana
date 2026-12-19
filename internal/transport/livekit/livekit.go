// Package livekit is the LiveKit transport. It joins a Session's call with
// one connection per SFU and room, publishes Sorana's audio as Opus, decodes
// the Participants' audio, and encrypts media end to end with one key ring
// per participant identity, in the frame format of LiveKit's JS SDK.
//
// In an encrypted call, media never travels in plaintext: without an active
// key of its own the transport publishes nothing, and frames it cannot
// decrypt are dropped. Both are reported as KeyMissing events.
package livekit

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/livekit/protocol/livekit"
	protoLogger "github.com/livekit/protocol/logger"
	lksdk "github.com/livekit/server-sdk-go/v2"
	"github.com/livekit/server-sdk-go/v2/e2ee"
	e2eetypes "github.com/livekit/server-sdk-go/v2/e2ee/types"
	sdkinterceptor "github.com/livekit/server-sdk-go/v2/pkg/interceptor"
	"github.com/pion/interceptor"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"

	"drkr.io/sorana/audio"
	"drkr.io/sorana/internal/calltransport"
	"drkr.io/sorana/internal/clock"
	"drkr.io/sorana/internal/dsp"
	"drkr.io/sorana/transport"
)

// DefaultRotationDelay is how long UpdateKeys waits before sending with a
// new key of Sorana's own, so receivers hold it first (MatrixRTC uses a key
// 1 s after distributing it).
const DefaultRotationDelay = time.Second

// ErrNotEncrypted is returned by key operations on an unencrypted call.
var ErrNotEncrypted = errors.New("livekit: the call is not encrypted")

// errNotPublishing means the outbound track is still being published.
var errNotPublishing = errors.New("livekit: not publishing yet")

// Config configures a Transport.
type Config struct {
	// Endpoints are the Join descriptor's endpoints. All tokens must name
	// the same participant identity: Sorana's identity in the call.
	Endpoints []Endpoint
	// Encrypted selects end-to-end GCM media encryption.
	Encrypted bool
	// Keys is the initial key set; see UpdateKeys. Only for encrypted calls.
	Keys []calltransport.Key
	// Clock times key rotation.
	Clock clock.Clock
	// RotationDelay defaults to DefaultRotationDelay.
	RotationDelay time.Duration
	// OnEvent, if set, receives Events. It must not block.
	OnEvent func(Event)
	// Log defaults to slog.Default(). Identities and keys are never logged.
	Log *slog.Logger
}

// EventKind says what an Event reports.
type EventKind int

const (
	// ParticipantJoined: Identity is now in the call, on any connection.
	ParticipantJoined EventKind = iota + 1
	// ParticipantLeft: Identity has left every connection.
	ParticipantLeft
	// KeyMissing: media of Identity (Sorana's own identity for sent
	// media) needs key Index, which is missing or wrong. That audio is
	// silent until KeyRestored. Reported once per episode.
	KeyMissing
	// KeyRestored ends a KeyMissing episode.
	KeyRestored
	// EncryptionMismatch: Identity published a track whose encryption
	// differs from the call's. It is not played.
	EncryptionMismatch
)

// Event is something the Session may need to act on.
type Event struct {
	Kind     EventKind
	Identity string
	Index    uint32
}

// Transport is a LiveKit transport. It implements calltransport.Keyed,
// calltransport.Connected and transport.RTTReporter.
type Transport struct {
	cfg      Config
	specs    []connSpec
	identity string
	log      *slog.Logger
	rttIC    interceptor.Factory

	// keyMu serialises key changes and the pending activation.
	keyMu      sync.Mutex
	local      keyring
	ownKeys    map[uint32][]byte
	pending    clock.Timer
	pendingTok uint64

	ringsMu sync.Mutex
	rings   map[string]*keyring

	mu         sync.Mutex
	conns      []*conn
	presence   map[string]int
	onFrame    func(audio.Frame)
	started    bool
	publishing bool
	closed     bool
	err        error
	wg         sync.WaitGroup
	stopOnce   sync.Once
	done       chan struct{}
	stopped    atomic.Bool

	tracks  atomic.Pointer[[]*lksdk.LocalTrack]
	inbound atomic.Pointer[reader]
	rttMS   atomic.Uint32

	// Publish state; Publish runs on one goroutine.
	enc        *dsp.Encoder
	pkt        []byte
	rtpTS      uint32
	last       time.Time
	ownMissing bool
}

var (
	_ calltransport.Keyed     = (*Transport)(nil)
	_ calltransport.Connected = (*Transport)(nil)
	_ transport.RTTReporter   = (*Transport)(nil)
)

// New validates cfg and plans the connections. It does not connect: Start
// does.
func New(cfg Config) (*Transport, error) {
	if cfg.Clock == nil {
		return nil, errors.New("livekit: Config.Clock is required")
	}
	if cfg.RotationDelay <= 0 {
		cfg.RotationDelay = DefaultRotationDelay
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if !cfg.Encrypted && len(cfg.Keys) > 0 {
		return nil, errors.New("livekit: media keys given for an unencrypted call")
	}
	specs, identity, err := plan(cfg.Endpoints)
	if err != nil {
		return nil, err
	}
	enc, err := dsp.NewEncoder(dsp.DefaultBitrate)
	if err != nil {
		return nil, err
	}
	t := &Transport{
		cfg:      cfg,
		specs:    specs,
		identity: identity,
		log:      cfg.Log,
		ownKeys:  map[uint32][]byte{},
		rings:    map[string]*keyring{},
		presence: map[string]int{},
		done:     make(chan struct{}),
		enc:      enc,
		pkt:      make([]byte, dsp.MaxPacketBytes),
		rtpTS:    rand.Uint32(),
	}
	t.rttIC = sdkinterceptor.NewRTTInterceptorFactory(func(ms uint32) { t.rttMS.Store(ms) })
	if cfg.Encrypted {
		if err := t.UpdateKeys(cfg.Keys); err != nil {
			return nil, err
		}
	}
	return t, nil
}

// Identity returns Sorana's participant identity in the call.
func (t *Transport) Identity() string { return t.identity }

// Start connects to every SFU, subscribes to the Participants' audio and,
// once a key is active (at once for an unencrypted call), publishes
// Sorana's track. It returns when every connection is up; the transport
// stops when ctx is done.
func (t *Transport) Start(ctx context.Context, onFrame func(audio.Frame)) error {
	t.mu.Lock()
	if t.started || t.closed {
		t.mu.Unlock()
		return errors.New("livekit: transport already started")
	}
	t.started = true
	t.onFrame = onFrame
	t.mu.Unlock()

	for _, s := range t.specs {
		c := &conn{t: t, spec: s, seen: map[string]bool{}}
		c.room = lksdk.NewRoom(c.callbacks())
		// The SDK logs participant identities in clear; Sorana's logs
		// must not, and the transport reports what matters itself.
		opts := []lksdk.ConnectOption{
			lksdk.WithAutoSubscribe(s.subscribe),
			lksdk.WithLogger(protoLogger.GetDiscardLogger()),
		}
		if s.publish {
			opts = append(opts,
				lksdk.WithInterceptors([]interceptor.Factory{t.rttIC}),
				lksdk.WithIncludeDefaultInterceptors(true))
		}
		if err := c.room.JoinWithContextAndToken(ctx, s.url, s.token, opts...); err != nil {
			err = fmt.Errorf("livekit: join %s: %w", host(s.url), err)
			t.stop(err)
			return err
		}
		if got := c.room.LocalParticipant.Identity(); got != t.identity {
			c.room.Disconnect()
			err := fmt.Errorf("livekit: %s joined under a different identity than the token names", host(s.url))
			t.stop(err)
			return err
		}
		t.mu.Lock()
		if t.closed {
			t.mu.Unlock()
			c.room.Disconnect()
			return errors.New("livekit: stopped while connecting")
		}
		t.conns = append(t.conns, c)
		t.mu.Unlock()
		for _, rp := range c.room.GetRemoteParticipants() {
			c.joined(rp.Identity())
		}
	}
	context.AfterFunc(ctx, func() { t.stop(nil) })
	t.maybePublish()
	return nil
}

// Publish encodes one 48 kHz frame and sends it on every publish
// connection. Without an active key it sends nothing and returns an error.
func (t *Transport) Publish(f audio.Frame) error {
	tracks := t.tracks.Load()
	if tracks == nil {
		if t.cfg.Encrypted {
			if _, _, _, ok := t.local.current(); !ok {
				t.ownKeyMissing()
				return errNoKey
			}
		}
		return errNotPublishing
	}
	n, err := t.enc.Encode(f, t.pkt)
	if err != nil {
		return err
	}
	// RTP time runs in whole frames; after an idle gap it jumps by the gap,
	// so receivers see silence rather than late audio.
	now := t.cfg.Clock.Now()
	step := uint32(audio.OutFrameSamples)
	if !t.last.IsZero() {
		if gap := now.Sub(t.last); gap > 3*audio.FrameDuration {
			step = uint32(gap/audio.FrameDuration) * audio.OutFrameSamples
		}
	}
	t.last = now
	t.rtpTS += step
	ts := t.rtpTS
	if ts == 0 { // 0 means "unset" to the SDK
		ts = 1
	}
	sample := media.Sample{Data: t.pkt[:n], Duration: audio.FrameDuration, PacketTimestamp: ts}
	for _, tr := range *tracks {
		if err := tr.WriteSample(sample, nil); err != nil {
			if errors.Is(err, errNoKey) {
				t.ownKeyMissing()
			}
			return err
		}
	}
	if t.ownMissing {
		t.ownMissing = false
		t.emit(Event{Kind: KeyRestored, Identity: t.identity, Index: t.local.CurrentKeyIndex()})
	}
	return nil
}

func (t *Transport) ownKeyMissing() {
	if !t.ownMissing {
		t.ownMissing = true
		t.emit(Event{Kind: KeyMissing, Identity: t.identity, Index: t.local.CurrentKeyIndex()})
	}
}

// RTT returns the latest round-trip time to the SFU Sorana publishes on,
// from its receiver reports; 0 until the first one.
func (t *Transport) RTT() time.Duration {
	return time.Duration(t.rttMS.Load()) * time.Millisecond
}

// Done is closed once the transport has stopped.
func (t *Transport) Done() <-chan struct{} { return t.done }

// Err is nil if the transport was told to stop, or says why it lost the
// call: a connection the SFU closed, for example after a duplicate-identity
// kick, which leaves writes failing silently.
func (t *Transport) Err() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.err
}

// Close leaves the call and waits for the transport's goroutines.
func (t *Transport) Close() error {
	t.stop(nil)
	<-t.done
	return nil
}

// stop ends the transport once; err is why it lost the call, nil if told to.
func (t *Transport) stop(err error) {
	t.stopOnce.Do(func() {
		t.stopped.Store(true)
		t.mu.Lock()
		t.closed = true
		t.err = err
		conns := t.conns
		t.mu.Unlock()
		t.keyMu.Lock()
		t.cancelPendingLocked()
		t.keyMu.Unlock()
		// Callers include SDK callbacks, which must not wait for their
		// own room to close.
		go func() {
			for _, c := range conns {
				c.room.Disconnect()
			}
			t.wg.Wait()
			close(t.done)
		}()
	})
}

func (t *Transport) emit(e Event) {
	if t.cfg.OnEvent != nil {
		t.cfg.OnEvent(e)
	}
}

// maybePublish publishes Sorana's tracks once the transport is started and,
// in an encrypted call, a key of its own is active.
func (t *Transport) maybePublish() {
	if t.cfg.Encrypted {
		if _, _, _, ok := t.local.current(); !ok {
			return
		}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.started || t.publishing || t.closed || len(t.conns) < len(t.specs) {
		return
	}
	t.publishing = true
	conns := t.conns
	t.wg.Add(1)
	go t.publishTracks(conns)
}

func (t *Transport) publishTracks(conns []*conn) {
	defer t.wg.Done()
	encryption := livekit.Encryption_NONE
	if t.cfg.Encrypted {
		encryption = livekit.Encryption_GCM
	}
	var tracks []*lksdk.LocalTrack
	for _, c := range conns {
		if !c.spec.publish {
			continue
		}
		var opts []lksdk.LocalTrackOptions
		if t.cfg.Encrypted {
			opts = append(opts, lksdk.WithFrameEncryptor(&frameEncryptor{ring: &t.local}))
		}
		tr, err := lksdk.NewLocalSampleTrack(webrtc.RTPCodecCapability{
			MimeType:  webrtc.MimeTypeOpus,
			ClockRate: audio.OutRate,
			Channels:  2,
		}, opts...)
		if err == nil {
			_, err = c.room.LocalParticipant.PublishTrack(tr, &lksdk.TrackPublicationOptions{
				Name:       "sorana",
				Source:     livekit.TrackSource_MICROPHONE,
				Encryption: encryption,
			})
		}
		if err != nil {
			t.stop(fmt.Errorf("livekit: publish on %s: %w", host(c.spec.url), err))
			return
		}
		tracks = append(tracks, tr)
	}
	t.tracks.Store(&tracks)
}

// ---- keys ----

// UpdateKeys replaces the call's key set. For other identities the set is
// taken as is: their rings hold exactly the listed keys, and identities not
// listed are forgotten. For Sorana's own identity, the listed keys are
// installed at once, and a key the transport did not hold before becomes
// the one it sends with RotationDelay later (the last such key, if several);
// until then it keeps sending with its current key. The very first own key
// is used at once. If the current key is dropped with no new one, the last
// listed own key is used at once; with no own key listed, nothing is sent.
func (t *Transport) UpdateKeys(keys []calltransport.Key) error {
	if !t.cfg.Encrypted {
		return ErrNotEncrypted
	}
	own := map[uint32][]byte{}
	var ownOrder []uint32
	remote := map[string]map[uint32][]byte{}
	for i, k := range keys {
		if k.Identity == "" {
			return fmt.Errorf("livekit: key %d names no identity", i)
		}
		if k.Index >= keyRingSize {
			return fmt.Errorf("livekit: key %d index %d is over %d", i, k.Index, keyRingSize-1)
		}
		key, err := deriveKey(k.Secret)
		if err != nil {
			return fmt.Errorf("livekit: key %d: %w", i, err)
		}
		if k.Identity == t.identity {
			own[k.Index] = key
			ownOrder = append(ownOrder, k.Index)
			continue
		}
		if remote[k.Identity] == nil {
			remote[k.Identity] = map[uint32][]byte{}
		}
		remote[k.Identity][k.Index] = key
	}

	t.keyMu.Lock()
	t.ringsMu.Lock()
	for id, r := range t.rings {
		if _, ok := remote[id]; !ok {
			r.replace(nil, false)
		}
	}
	for id, ks := range remote {
		t.ringLocked(id).replace(ks, false)
	}
	t.ringsMu.Unlock()

	newest, isNew := uint32(0), false
	for _, i := range ownOrder {
		if !t.local.has(i, own[i]) {
			newest, isNew = i, true
		}
	}
	t.cancelPendingLocked()
	t.ownKeys = own
	cur, _, _, active := t.local.current()
	_, curListed := own[cur]
	activateNow := false
	switch {
	case len(own) == 0:
		t.local.replace(nil, false)
	case !active:
		t.local.replace(own, false)
		activateNow = true
	case isNew && newest != cur:
		t.local.replace(own, true)
		t.scheduleLocked(newest)
	case !curListed:
		t.local.replace(own, false)
		activateNow = true
	default:
		t.local.replace(own, false)
	}
	if activateNow {
		_ = t.local.activate(ownOrder[len(ownOrder)-1])
	}
	t.keyMu.Unlock()
	if activateNow {
		t.maybePublish()
	}
	return nil
}

// scheduleLocked activates own key i after RotationDelay, then drops own
// keys no longer listed.
func (t *Transport) scheduleLocked(i uint32) {
	tok := t.pendingTok
	t.pending = t.cfg.Clock.AfterFunc(t.cfg.RotationDelay, func() {
		t.keyMu.Lock()
		defer t.keyMu.Unlock()
		if t.pendingTok != tok {
			return
		}
		t.pending = nil
		if t.local.activate(i) == nil {
			t.local.replace(t.ownKeys, false)
		}
	})
}

func (t *Transport) cancelPendingLocked() {
	t.pendingTok++
	if t.pending != nil {
		t.pending.Stop()
		t.pending = nil
	}
}

// InstallLocalKey adds a key of Sorana's own at index without sending with
// it; ActivateLocalKey does that. For Integrations in process, such as the
// Matrix adapter, which time rotation themselves.
func (t *Transport) InstallLocalKey(index uint32, secret []byte) error {
	key, err := t.checkKey(index, secret)
	if err != nil {
		return err
	}
	t.keyMu.Lock()
	t.ownKeys[index] = key
	t.local.install(index, key)
	t.keyMu.Unlock()
	return nil
}

// ActivateLocalKey sends with the installed own key at index from the next
// frame on, publishing Sorana's track if this is the first active key. It
// cancels a rotation UpdateKeys scheduled.
func (t *Transport) ActivateLocalKey(index uint32) error {
	if !t.cfg.Encrypted {
		return ErrNotEncrypted
	}
	t.keyMu.Lock()
	t.cancelPendingLocked()
	err := t.local.activate(index)
	t.keyMu.Unlock()
	if err != nil {
		return err
	}
	t.maybePublish()
	return nil
}

// SetRemoteKey installs a key of another participant identity.
func (t *Transport) SetRemoteKey(identity string, index uint32, secret []byte) error {
	if identity == "" || identity == t.identity {
		return errors.New("livekit: a remote key needs another participant's identity")
	}
	key, err := t.checkKey(index, secret)
	if err != nil {
		return err
	}
	t.ring(identity).install(index, key)
	return nil
}

// ForgetParticipant deletes every key of identity.
func (t *Transport) ForgetParticipant(identity string) {
	t.ringsMu.Lock()
	if r := t.rings[identity]; r != nil {
		r.replace(nil, false)
	}
	t.ringsMu.Unlock()
}

func (t *Transport) checkKey(index uint32, secret []byte) ([]byte, error) {
	if !t.cfg.Encrypted {
		return nil, ErrNotEncrypted
	}
	if index >= keyRingSize {
		return nil, fmt.Errorf("livekit: key index %d is over %d", index, keyRingSize-1)
	}
	return deriveKey(secret)
}

// ring returns identity's key ring, creating an empty one: a track can
// arrive before its keys.
func (t *Transport) ring(identity string) *keyring {
	t.ringsMu.Lock()
	defer t.ringsMu.Unlock()
	return t.ringLocked(identity)
}

func (t *Transport) ringLocked(identity string) *keyring {
	r := t.rings[identity]
	if r == nil {
		r = &keyring{}
		t.rings[identity] = r
	}
	return r
}

// ---- connections ----

// conn is one LiveKit connection.
type conn struct {
	t    *Transport
	spec connSpec
	room *lksdk.Room
	// seen holds the remote identities on this connection, under t.mu.
	seen map[string]bool
}

func (c *conn) callbacks() *lksdk.RoomCallback {
	return &lksdk.RoomCallback{
		OnDisconnectedWithReason: func(reason lksdk.DisconnectionReason) {
			c.t.stop(fmt.Errorf("livekit: disconnected from %s: %s", host(c.spec.url), reason))
		},
		OnParticipantConnected:    func(rp *lksdk.RemoteParticipant) { c.joined(rp.Identity()) },
		OnParticipantDisconnected: func(rp *lksdk.RemoteParticipant) { c.left(rp.Identity()) },
		ParticipantCallback: lksdk.ParticipantCallback{
			OnTrackSubscribed: c.subscribed,
		},
	}
}

func (c *conn) joined(identity string) {
	t := c.t
	t.mu.Lock()
	first := false
	if !c.seen[identity] {
		c.seen[identity] = true
		t.presence[identity]++
		first = t.presence[identity] == 1
	}
	t.mu.Unlock()
	if first {
		t.emit(Event{Kind: ParticipantJoined, Identity: identity})
	}
}

func (c *conn) left(identity string) {
	t := c.t
	t.mu.Lock()
	last := false
	if c.seen[identity] {
		delete(c.seen, identity)
		t.presence[identity]--
		if t.presence[identity] == 0 {
			delete(t.presence, identity)
			last = true
		}
	}
	t.mu.Unlock()
	if last {
		t.emit(Event{Kind: ParticipantLeft, Identity: identity})
	}
}

// subscribed starts reading a remote Opus track whose encryption matches
// the call's.
func (c *conn) subscribed(track *webrtc.TrackRemote, pub *lksdk.RemoteTrackPublication, rp *lksdk.RemoteParticipant) {
	t := c.t
	if track.Kind() != webrtc.RTPCodecTypeAudio || !strings.EqualFold(track.Codec().MimeType, webrtc.MimeTypeOpus) {
		_ = pub.SetSubscribed(false)
		return
	}
	id := rp.Identity()
	encrypted := pub.TrackInfo().GetEncryption() != livekit.Encryption_NONE
	if encrypted != t.cfg.Encrypted {
		_ = pub.SetSubscribed(false)
		t.emit(Event{Kind: EncryptionMismatch, Identity: id})
		return
	}
	var dec e2eetypes.FrameDecryptor = plainFrames{}
	if encrypted {
		d, err := lksdk.NewFrameDecryptor(t.ring(id), lksdk.CodecOpus, c.room.SifTrailer())
		if err != nil {
			t.log.Error("livekit: frame decryptor", "err", err)
			return
		}
		dec = &keyedDecryptor{t: t, identity: id, dec: d}
	}
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return
	}
	t.wg.Add(1)
	t.mu.Unlock()
	go t.read(track, dec)
}

// reader marks the track whose audio the Session hears.
type reader struct{}

// read decodes one remote track to 16 kHz frames. Only one track feeds the
// Session at a time, the first to deliver audio; calls are one-to-one, and
// a second party is the Session's to handle.
func (t *Transport) read(track *webrtc.TrackRemote, dec e2eetypes.FrameDecryptor) {
	defer t.wg.Done()
	r := &reader{}
	defer t.inbound.CompareAndSwap(r, nil)
	d, err := dsp.NewDecoder(audio.InRate)
	if err != nil {
		t.log.Error("livekit: opus decoder", "err", err)
		return
	}
	td := e2ee.NewTrackDecryptor(track, dec)
	frame := make(audio.Frame, 0, audio.InFrameSamples)
	for {
		s, err := td.ReadSample()
		if err != nil {
			return // track closed
		}
		if t.stopped.Load() {
			return
		}
		if !t.inbound.CompareAndSwap(nil, r) && t.inbound.Load() != r {
			continue
		}
		pcm, err := d.Decode(s.Data)
		if err != nil {
			continue
		}
		for len(pcm) > 0 {
			n := min(audio.InFrameSamples-len(frame), len(pcm))
			frame = append(frame, pcm[:n]...)
			pcm = pcm[n:]
			if len(frame) == audio.InFrameSamples {
				// The Session keeps the frame, so each one is fresh.
				t.onFrame(frame)
				frame = make(audio.Frame, 0, audio.InFrameSamples)
			}
		}
	}
}

// keyedDecryptor decrypts one remote track. A frame it cannot decrypt is
// dropped (returned as nil, which the SDK skips) and starts a KeyMissing
// episode; the next decrypted frame ends it. It runs on the track's reader.
type keyedDecryptor struct {
	t        *Transport
	identity string
	dec      e2eetypes.FrameDecryptor
	missing  bool
}

func (k *keyedDecryptor) DecryptFrame(p []byte) ([]byte, error) {
	out, err := k.dec.DecryptFrame(p)
	if err != nil {
		if !k.missing {
			k.missing = true
			var kid uint32
			if len(p) > 0 {
				kid = uint32(p[len(p)-1])
			}
			k.t.emit(Event{Kind: KeyMissing, Identity: k.identity, Index: kid})
		}
		return nil, nil
	}
	if out != nil && k.missing {
		k.missing = false
		k.t.emit(Event{Kind: KeyRestored, Identity: k.identity, Index: uint32(p[len(p)-1])})
	}
	return out, nil
}

// plainFrames passes frames of an unencrypted call through.
type plainFrames struct{}

func (plainFrames) DecryptFrame(p []byte) ([]byte, error) { return p, nil }

// host returns a URL's host for messages; the URL carries no secret, but
// only the host is needed.
func host(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		return u.Host
	}
	return "endpoint"
}
