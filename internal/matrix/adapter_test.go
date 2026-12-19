package matrix_test

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/crypto/cryptohelper"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/clock"
	"drkr.io/sorana/internal/config"
	"drkr.io/sorana/internal/matrix"
	"drkr.io/sorana/internal/matrix/matrixtest"
	"drkr.io/sorana/internal/transport/livekit"
)

// testClock is a manual clock: Advance fires due callbacks in order.
type testClock struct {
	mu     sync.Mutex
	now    time.Time
	seq    int
	timers []*testTimer
}

type testTimer struct {
	c   *testClock
	at  time.Time
	seq int
	f   func()
	on  bool
}

func newTestClock() *testClock {
	return &testClock{now: time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)}
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) AfterFunc(d time.Duration, f func()) clock.Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seq++
	t := &testTimer{c: c, at: c.now.Add(d), seq: c.seq, f: f, on: true}
	c.timers = append(c.timers, t)
	return t
}

func (t *testTimer) Stop() bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	was := t.on
	t.on = false
	return was
}

func (t *testTimer) Reset(d time.Duration) bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	was := t.on
	t.c.seq++
	t.at, t.seq, t.on = t.c.now.Add(d), t.c.seq, true
	if !slices.Contains(t.c.timers, t) {
		t.c.timers = append(t.c.timers, t)
	}
	return was
}

// Advance moves time forward by d, firing due callbacks in time order.
func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	end := c.now.Add(d)
	c.mu.Unlock()
	for {
		c.mu.Lock()
		var next *testTimer
		for _, t := range c.timers {
			if t.on && !t.at.After(end) && (next == nil || t.at.Before(next.at) || t.at.Equal(next.at) && t.seq < next.seq) {
				next = t
			}
		}
		if next == nil {
			c.now = end
			c.timers = slices.DeleteFunc(c.timers, func(t *testTimer) bool { return !t.on })
			c.mu.Unlock()
			return
		}
		next.on = false
		if next.at.After(c.now) {
			c.now = next.at
		}
		c.mu.Unlock()
		next.f()
	}
}

// fakeHost records what the adapter asks of the daemon.
type fakeHost struct {
	mu        sync.Mutex
	rings     []*ringRec
	attaches  []matrix.Attach
	calls     []*fakeCall
	abandoned []string
	// reasons are the abandoned calls' reasons, by Session ID.
	reasons map[string]soranav1.SessionStateReason
	nextID  int
}

type ringRec struct {
	ring      matrix.Ring
	answer    func(matrix.Answer)
	withdrawn bool
}

func (h *fakeHost) Ring(r matrix.Ring, answer func(matrix.Answer)) func() {
	h.mu.Lock()
	defer h.mu.Unlock()
	rec := &ringRec{ring: r, answer: answer}
	h.rings = append(h.rings, rec)
	return func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		rec.withdrawn = true
	}
}

func (h *fakeHost) Attach(_ context.Context, a matrix.Attach) (matrix.Call, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	c := &fakeCall{installed: map[uint32][]byte{}, remote: map[string]map[uint32][]byte{}, done: make(chan struct{})}
	h.attaches = append(h.attaches, a)
	h.calls = append(h.calls, c)
	return c, nil
}

func (h *fakeHost) Abandon(id string, reason soranav1.SessionStateReason) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.abandoned = append(h.abandoned, id)
	if h.reasons == nil {
		h.reasons = map[string]soranav1.SessionStateReason{}
	}
	h.reasons[id] = reason
}

// abandonReason is the reason Session id was abandoned with, if it was.
func (h *fakeHost) abandonReason(id string) (soranav1.SessionStateReason, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	r, ok := h.reasons[id]
	return r, ok
}

func (h *fakeHost) ringCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.rings)
}

func (h *fakeHost) ring(i int) *ringRec {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.rings[i]
}

func (h *fakeHost) withdrawn(i int) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.rings[i].withdrawn
}

func (h *fakeHost) attachCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.attaches)
}

func (h *fakeHost) attach(i int) (matrix.Attach, *fakeCall) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.attaches[i], h.calls[i]
}

// accept answers ring i.
func (h *fakeHost) accept(i int) string {
	h.mu.Lock()
	h.nextID++
	sid := fmt.Sprintf("session-%d", h.nextID)
	rec := h.rings[i]
	h.mu.Unlock()
	rec.answer(matrix.Answer{Accepted: true, SessionID: sid, Language: "en"})
	return sid
}

type rejection struct {
	participant, device string
	reason              soranav1.MediaKeyRejectedReason
}

// fakeCall records the adapter's key and lifecycle calls.
type fakeCall struct {
	mu        sync.Mutex
	installed map[uint32][]byte
	installs  []uint32
	active    []uint32
	remote    map[string]map[uint32][]byte
	forgotten []string
	rejected  []rejection
	ended     []soranav1.SessionStateReason
	done      chan struct{}
}

func (c *fakeCall) InstallLocalKey(index uint32, secret []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.installed[index] = slices.Clone(secret)
	c.installs = append(c.installs, index)
	return nil
}

func (c *fakeCall) ActivateLocalKey(index uint32) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.active = append(c.active, index)
	return nil
}

func (c *fakeCall) SetRemoteKey(identity string, index uint32, secret []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.remote[identity] == nil {
		c.remote[identity] = map[uint32][]byte{}
	}
	c.remote[identity][index] = slices.Clone(secret)
	return nil
}

func (c *fakeCall) ForgetParticipant(identity string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.forgotten = append(c.forgotten, identity)
	delete(c.remote, identity)
}

func (c *fakeCall) KeyRejected(participant, device string, reason soranav1.MediaKeyRejectedReason) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rejected = append(c.rejected, rejection{participant, device, reason})
}

func (c *fakeCall) End(reason soranav1.SessionStateReason) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ended = append(c.ended, reason)
	if len(c.ended) == 1 {
		close(c.done)
	}
}

func (c *fakeCall) Done() <-chan struct{} { return c.done }

// callView is a snapshot of a fakeCall.
type callView struct {
	installed map[uint32][]byte
	installs  []uint32
	active    []uint32
	remote    map[string]map[uint32][]byte
	forgotten []string
	rejected  []rejection
	ended     []soranav1.SessionStateReason
}

func (c *fakeCall) snapshot() callView {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := callView{
		installed: map[uint32][]byte{}, remote: map[string]map[uint32][]byte{},
		installs: slices.Clone(c.installs), active: slices.Clone(c.active), forgotten: slices.Clone(c.forgotten),
		rejected: slices.Clone(c.rejected), ended: slices.Clone(c.ended),
	}
	for k, v := range c.installed {
		s.installed[k] = v
	}
	for k, v := range c.remote {
		s.remote[k] = maps.Clone(v)
	}
	return s
}

// waitFor polls cond until it holds.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

const (
	alice         = id.UserID("@alice:example.org")
	bob           = id.UserID("@bob:example.org")
	alicePassword = "alice password"
	bobPassword   = "bob password"
	sfuURL        = "wss://127.0.0.1:7880"
)

// fixture is a running adapter of the assistant's provisioned device,
// with alice's cross-signed phone in a direct room.
type fixture struct {
	t      *testing.T
	hs     *matrixtest.Homeserver
	jwt    *matrixtest.JWTService
	clk    *testClock
	host   *fakeHost
	a      *matrix.Adapter
	self   id.DeviceID
	room   id.RoomID
	phone  *cryptohelper.CryptoHelper
	sticky bool
	// focus overrides the transport members publish.
	focus map[string]any
}

type fixtureOptions struct {
	// features the homeserver advertises.
	features []string
	// sticky: alice's client writes sticky memberships.
	sticky bool
	// room overrides the direct room.
	members    []id.UserID
	allowRooms bool
}

func newFixture(t *testing.T, o fixtureOptions) *fixture { return newFixtureWith(t, o, nil) }

// newFixtureWith runs setup before the adapter starts.
func newFixtureWith(t *testing.T, o fixtureOptions, setup func(*fixture)) *fixture {
	t.Helper()
	ctx := context.Background()
	f := &fixture{t: t, clk: newTestClock(), host: &fakeHost{}, sticky: o.sticky}
	f.hs = matrixtest.NewHomeserver(t)
	f.hs.SetNow(f.clk.Now)
	f.hs.SetFeatures(o.features...)
	f.hs.AddUser(alice, alicePassword)
	f.hs.AddUser(bob, bobPassword)
	rk := f.hs.BootstrapCrossSigning(t)
	dir := filepath.Join(t.TempDir(), "matrix")
	creds, err := matrix.Provision(ctx, matrix.ProvisionOptions{
		Homeserver: f.hs.URL, UserID: matrixtest.UserID, DeviceName: "Sorana", Login: matrix.Login{Password: matrixtest.Password},
		RecoveryKey: func() (string, error) { return rk, nil }, DataDir: dir,
		StorePath: filepath.Join(dir, "crypto.db"), CredentialsPath: filepath.Join(dir, "credentials.json"),
	})
	if err != nil {
		t.Fatal(err)
	}
	f.self = creds.DeviceID
	f.phone = f.hs.Client(t, alice, alicePassword, "alice phone")
	t.Cleanup(func() { _ = f.phone.Close() })
	if _, err := f.phone.Machine().GenerateAndVerifyWithRecoveryKey(ctx); err != nil {
		t.Fatal(err)
	}
	members := o.members
	if members == nil {
		members = []id.UserID{matrixtest.UserID, alice}
	}
	f.room = f.hs.CreateRoom(members...)
	f.jwt = matrixtest.NewJWTService(t, sfuURL)
	cfg := &config.Matrix{
		Homeserver: f.hs.URL, UserID: string(matrixtest.UserID), DataDir: dir,
		AllowUsers: []string{string(alice)}, RingTimeout: 30 * time.Second,
		Foci: config.MatrixFoci{PrivateNetworks: []string{"127.0.0.0/8"}},
	}
	if o.allowRooms {
		cfg.AllowRooms = []string{string(f.room)}
	}
	if setup != nil {
		setup(f)
	}
	log := slog.New(slog.NewTextHandler(t.Output(), &slog.HandlerOptions{Level: slog.LevelDebug}))
	f.a, err = matrix.New(matrix.Options{Config: cfg, Host: f.host, Clock: f.clk, Log: log, FociRootCAs: f.jwt.RootCAs()})
	if err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- f.a.Run(runCtx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run: %v", err)
		}
	})
	return f
}

func (f *fixture) device() id.DeviceID { return f.phone.Machine().Client.DeviceID }

// join writes a membership of user's device in the room-wide call.
func (f *fixture) join(user id.UserID, dev id.DeviceID, memberID string) {
	f.t.Helper()
	focus := map[string]any{"type": "livekit", "livekit_service_url": f.jwt.URL, "livekit_alias": string(f.room)}
	if f.focus != nil {
		focus = f.focus
	}
	if f.sticky {
		f.hs.Send(user, dev, f.room, "org.matrix.msc4143.rtc.member", nil, map[string]any{
			"slot_id":            "m.call#ROOM",
			"application":        map[string]any{"type": "m.call"},
			"member":             map[string]any{"user_id": user, "device_id": dev, "id": memberID, "membership": "join"},
			"transports":         map[string]any{"published": []any{focus}},
			"msc4354_sticky_key": memberID,
		}, time.Hour)
		return
	}
	sk := "_" + string(user) + "_" + string(dev) + "_m.call"
	f.hs.Send(user, dev, f.room, "org.matrix.msc3401.call.member", &sk, map[string]any{
		"application": "m.call", "call_id": "", "scope": "m.room", "device_id": dev,
		"membershipID": memberID, "expires": 4 * time.Hour / time.Millisecond,
		"focus_active":   map[string]any{"type": "livekit", "focus_selection": "oldest_membership"},
		"foci_preferred": []any{focus},
	}, 0)
}

// leave ends a membership written by join.
func (f *fixture) leave(user id.UserID, dev id.DeviceID, memberID string) {
	f.t.Helper()
	if f.sticky {
		f.hs.Send(user, dev, f.room, "org.matrix.msc4143.rtc.member", nil, map[string]any{
			"slot_id": "m.call#ROOM", "member": map[string]any{"id": memberID, "membership": "leave"},
			"msc4354_sticky_key": memberID,
		}, time.Hour)
		return
	}
	sk := "_" + string(user) + "_" + string(dev) + "_m.call"
	f.hs.Send(user, dev, f.room, "org.matrix.msc3401.call.member", &sk, map[string]any{}, 0)
}

// ring sends a ring to the assistant, in the current or legacy format.
func (f *fixture) ring(legacy bool) id.EventID {
	mentions := map[string]any{"user_ids": []id.UserID{matrixtest.UserID}}
	if legacy {
		return f.hs.Send(alice, f.device(), f.room, "org.matrix.msc4075.call.notify", nil, map[string]any{
			"application": "m.call", "call_id": "", "notify_type": "ring", "m.mentions": mentions,
		}, 0)
	}
	return f.hs.Send(alice, f.device(), f.room, "org.matrix.msc4075.rtc.notification", nil, map[string]any{
		"slot_id": "m.call#ROOM", "m.mentions": mentions, "notification_type": "ring",
		"sender_ts": f.clk.Now().UnixMilli(), "lifetime": 30000,
	}, 0)
}

// answered rings alice's call through to a live Session.
func (f *fixture) answered() (matrix.Attach, *fakeCall) {
	f.t.Helper()
	f.join(alice, f.device(), "alice-phone")
	waitFor(f.t, "the ring", func() bool { return f.host.ringCount() == 1 })
	f.host.accept(0)
	waitFor(f.t, "the attach", func() bool { return f.host.attachCount() == 1 })
	at, c := f.host.attach(0)
	waitFor(f.t, "our first key", func() bool { return len(c.snapshot().installs) == 1 })
	f.a.Flush() // the key is distributed and its activation timed
	return at, c
}

// ownWrites are the assistant's membership writes.
func (f *fixture) ownWrites() []matrixtest.Write {
	var out []matrixtest.Write
	for _, w := range f.hs.Writes(matrixtest.UserID) {
		if strings.Contains(w.Type, "call.member") || strings.Contains(w.Type, "rtc.member") {
			out = append(out, w)
		}
	}
	return out
}

// receivedKeys syncs dev's client and returns the media keys it decrypts.
func receivedKeys(t *testing.T, ch *cryptohelper.CryptoHelper, since *string) []map[string]any {
	t.Helper()
	ctx := context.Background()
	cli := ch.Machine().Client
	resp, err := cli.SyncRequest(ctx, 0, *since, "", false, "")
	if err != nil {
		t.Fatal(err)
	}
	*since = resp.NextBatch
	var out []map[string]any
	for _, evt := range resp.ToDevice.Events {
		if evt.Type.Type != event.ToDeviceEncrypted.Type {
			continue
		}
		evt.Type.Class = event.ToDeviceEventType
		if err := evt.Content.ParseRaw(evt.Type); err != nil {
			t.Fatal(err)
		}
		dec := ch.Machine().HandleEncryptedEvent(ctx, evt)
		if dec == nil || !strings.Contains(dec.Type.Type, "encryption_key") {
			continue
		}
		var c map[string]any
		if err := json.Unmarshal(dec.Content.VeryRaw, &c); err != nil {
			t.Fatal(err)
		}
		c["type"] = dec.Type.Type
		out = append(out, c)
	}
	return out
}

// sendKey sends a media key from ch's device to the assistant's device.
func (f *fixture) sendKey(ch *cryptohelper.CryptoHelper, memberID string, claimed id.DeviceID, index int, encrypted bool) {
	f.t.Helper()
	ctx := context.Background()
	typ := event.Type{Type: "io.element.call.encryption_keys", Class: event.ToDeviceEventType}
	if f.sticky {
		typ.Type = "m.rtc.encryption_key"
	}
	mk := map[string]any{"index": index, "key": "c2VjcmV0LWtleS0xMjM0"}
	content := map[string]any{
		"room_id": f.room, "member_id": memberID, "media_key": mk, "keys": mk,
		"member": map[string]any{"claimed_device_id": claimed, "id": memberID},
	}
	mach := ch.Machine()
	if !encrypted {
		_, err := mach.Client.SendToDevice(ctx, typ, &mautrix.ReqSendToDevice{Messages: map[id.UserID]map[id.DeviceID]*event.Content{
			matrixtest.UserID: {f.self: {Raw: content}},
		}})
		if err != nil {
			f.t.Fatal(err)
		}
		return
	}
	dev, err := mach.GetOrFetchDevice(ctx, matrixtest.UserID, f.self)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := mach.SendEncryptedToDevice(ctx, dev, typ, event.Content{Raw: content}); err != nil {
		f.t.Fatal(err)
	}
}

func identitiesOf(user id.UserID, dev id.DeviceID, memberID string) []string {
	return []string{
		string(user) + ":" + string(dev),
		matrix.HashIdentity(string(user), memberID),
		matrix.HashIdentity(string(user), string(dev), memberID),
	}
}

var variants = []struct {
	name     string
	features []string
	sticky   bool
}{
	{"legacy", []string{"org.matrix.msc4140"}, false},
	{"sticky", []string{"org.matrix.msc4140", "org.matrix.msc4354"}, true},
}

// A call membership from an allowed user in a direct room rings the
// Agent once; on accept the call attaches through the member's JWT
// service and Sorana joins in the homeserver's format, its delayed leave
// scheduled first.
func TestAnswerOnMembership(t *testing.T) {
	for _, v := range variants {
		t.Run(v.name, func(t *testing.T) {
			f := newFixture(t, fixtureOptions{features: v.features, sticky: v.sticky})
			f.join(alice, f.device(), "alice-phone")
			waitFor(t, "the ring", func() bool { return f.host.ringCount() == 1 })
			r := f.host.ring(0).ring
			if r.Caller != string(alice) || r.Timeout != 30*time.Second || r.Metadata["matrix.room_id"] != string(f.room) {
				t.Fatalf("ring = %+v", r)
			}
			// The same membership again does not ring again.
			f.join(alice, f.device(), "alice-phone")
			f.a.Flush()
			sid := f.host.accept(0)
			waitFor(t, "the attach", func() bool { return f.host.attachCount() == 1 })
			at, c := f.host.attach(0)
			if at.SessionID != sid || at.Caller != string(alice) || at.Language != "en" || !at.Encrypted ||
				at.Metadata["matrix.caller"] != string(alice) {
				t.Fatalf("attach = %+v", at)
			}
			var purposes []livekit.Purpose
			for _, ep := range at.Endpoints {
				if ep.URL != sfuURL || !strings.HasPrefix(ep.Token, "service-jwt-") {
					t.Fatalf("endpoint %v", ep)
				}
				purposes = append(purposes, ep.Purpose)
			}
			sort.Slice(purposes, func(i, j int) bool { return purposes[i] < purposes[j] })
			if !slices.Equal(purposes, []livekit.Purpose{livekit.Publish, livekit.Subscribe}) {
				t.Fatalf("endpoint purposes = %v", purposes)
			}
			if reqs := f.jwt.Requests(); len(reqs) != 1 || reqs[0].Path != "/get_token" {
				t.Fatalf("JWT requests = %+v, want one /get_token shared by publish and subscribe", reqs)
			}
			if got := at.User(string(alice) + ":" + string(f.device())); got != string(alice) {
				t.Fatalf("User(alice's legacy identity) = %q", got)
			}
			waitFor(t, "our membership", func() bool { return len(f.ownWrites()) == 2 })
			// The adapter writes the membership and then, in the same loop
			// turn, installs its first key: let that turn finish.
			f.a.Flush()
			ws := f.ownWrites()
			leave, join := ws[0], ws[1]
			if leave.Delay != 30*time.Second || leave.DelayID == "" || join.Delay != 0 {
				t.Fatalf("writes = %+v, want the 30 s delayed leave before the join", ws)
			}
			var content map[string]any
			_ = json.Unmarshal(join.Content, &content)
			if v.sticky {
				member, _ := content["member"].(map[string]any)
				if join.Type != "org.matrix.msc4143.rtc.member" || join.StateKey != nil || join.Sticky != time.Hour ||
					member["membership"] != "join" || member["device_id"] != string(f.self) || content["slot_id"] != "m.call#ROOM" {
					t.Fatalf("sticky join = %+v %s", join, join.Content)
				}
				if leave.Type != join.Type || !strings.Contains(string(leave.Content), `"leave"`) {
					t.Fatalf("delayed leave = %s", leave.Content)
				}
			} else {
				wantKey := "_" + string(matrixtest.UserID) + "_" + string(f.self) + "_m.call"
				if join.Type != "org.matrix.msc3401.call.member" || join.StateKey == nil || *join.StateKey != wantKey ||
					content["device_id"] != string(f.self) || content["call_id"] != "" {
					t.Fatalf("legacy join = %+v %s", join, join.Content)
				}
				if string(leave.Content) != "{}" || *leave.StateKey != wantKey {
					t.Fatalf("delayed leave = %s", leave.Content)
				}
			}
			if got := c.snapshot().installs; len(got) != 1 {
				t.Fatalf("installs = %v", got)
			}
			if f.host.ringCount() != 1 || f.host.attachCount() != 1 {
				t.Fatal("more than one ring or Session for one call")
			}
		})
	}
}

// A ring rings the Agent before the caller's membership arrives, in both
// ring formats; the call attaches once the membership names a transport.
func TestAnswerOnRing(t *testing.T) {
	for _, v := range variants {
		for _, legacyRing := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/legacy_ring=%v", v.name, legacyRing), func(t *testing.T) {
				f := newFixture(t, fixtureOptions{features: v.features, sticky: v.sticky})
				f.ring(legacyRing)
				waitFor(t, "the ring", func() bool { return f.host.ringCount() == 1 })
				f.host.accept(0)
				f.a.Flush()
				if f.host.attachCount() != 0 {
					t.Fatal("attached before the caller joined")
				}
				f.join(alice, f.device(), "alice-phone")
				waitFor(t, "the attach", func() bool { return f.host.attachCount() == 1 })
				f.a.Flush()
				if f.host.ringCount() != 1 {
					t.Fatalf("%d rings for one call", f.host.ringCount())
				}
			})
		}
	}
}

// A ring the caller withdraws ends the Agent's ring: by a decline, by
// leaving before the answer, or by the ring expiring alone.
func TestRingEnds(t *testing.T) {
	t.Run("decline", func(t *testing.T) {
		f := newFixture(t, fixtureOptions{features: variants[1].features, sticky: true})
		ev := f.ring(false)
		waitFor(t, "the ring", func() bool { return f.host.ringCount() == 1 })
		f.hs.Send(alice, f.device(), f.room, "org.matrix.msc4310.rtc.decline", nil, map[string]any{
			"m.relates_to": map[string]any{"rel_type": "m.reference", "event_id": ev},
		}, 0)
		waitFor(t, "the withdrawal", func() bool { return f.host.withdrawn(0) })
	})
	t.Run("caller left", func(t *testing.T) {
		f := newFixture(t, fixtureOptions{features: variants[0].features})
		f.join(alice, f.device(), "alice-phone")
		waitFor(t, "the ring", func() bool { return f.host.ringCount() == 1 })
		f.leave(alice, f.device(), "alice-phone")
		waitFor(t, "the withdrawal", func() bool { return f.host.withdrawn(0) })
	})
	t.Run("ring expired", func(t *testing.T) {
		f := newFixture(t, fixtureOptions{features: variants[1].features, sticky: true})
		f.ring(false)
		waitFor(t, "the ring", func() bool { return f.host.ringCount() == 1 })
		f.clk.Advance(29 * time.Second)
		f.a.Flush()
		if f.host.withdrawn(0) {
			t.Fatal("withdrawn before the ring's lifetime")
		}
		f.clk.Advance(time.Second)
		f.a.Flush()
		if !f.host.withdrawn(0) {
			t.Fatal("not withdrawn when the ring expired")
		}
	})
}

// Calls from users not allowed, and from allowed users outside a direct
// or allowed room, are never offered.
func TestCallsNotOffered(t *testing.T) {
	t.Run("user not allowed", func(t *testing.T) {
		f := newFixture(t, fixtureOptions{features: variants[0].features, members: []id.UserID{matrixtest.UserID, bob}})
		f.join(bob, "BOBDEV", "bob")
		f.hs.Send(bob, "BOBDEV", f.room, "org.matrix.msc4075.call.notify", nil, map[string]any{
			"application": "m.call", "call_id": "", "notify_type": "ring",
			"m.mentions": map[string]any{"user_ids": []id.UserID{matrixtest.UserID}},
		}, 0)
		time.Sleep(200 * time.Millisecond)
		f.a.Flush()
		if n := f.host.ringCount(); n != 0 {
			t.Fatalf("%d rings, want none", n)
		}
	})
	t.Run("group room", func(t *testing.T) {
		f := newFixture(t, fixtureOptions{features: variants[0].features, members: []id.UserID{matrixtest.UserID, alice, bob}})
		f.join(alice, f.device(), "alice-phone")
		time.Sleep(200 * time.Millisecond)
		f.a.Flush()
		if n := f.host.ringCount(); n != 0 {
			t.Fatalf("%d rings, want none", n)
		}
	})
	t.Run("allowed group room", func(t *testing.T) {
		f := newFixture(t, fixtureOptions{features: variants[0].features, members: []id.UserID{matrixtest.UserID, alice, bob}, allowRooms: true})
		f.join(alice, f.device(), "alice-phone")
		waitFor(t, "the ring", func() bool { return f.host.ringCount() == 1 })
	})
}

// Media keys are accepted only Olm-encrypted from the device of the
// sender's membership, cross-signed; each dropped key is reported once
// per device. Sorana's key goes only to cross-signed member devices.
func TestKeyTrust(t *testing.T) {
	for _, v := range variants {
		t.Run(v.name, func(t *testing.T) {
			f := newFixture(t, fixtureOptions{features: v.features, sticky: v.sticky})
			laptop := f.hs.Client(t, alice, alicePassword, "alice laptop") // not cross-signed
			t.Cleanup(func() { _ = laptop.Close() })
			_, c := f.answered()

			// alice's phone gets our key; it is cross-signed.
			since := ""
			var got []map[string]any
			waitFor(t, "our key at alice's phone", func() bool {
				got = append(got, receivedKeys(t, f.phone, &since)...)
				return len(got) > 0
			})
			wantType := "io.element.call.encryption_keys"
			if v.sticky {
				wantType = "m.rtc.encryption_key"
			}
			mk, _ := got[0]["media_key"].(map[string]any)
			if got[0]["type"] != wantType || got[0]["room_id"] != string(f.room) || mk["index"] != float64(0) {
				t.Fatalf("key at alice's phone = %v", got[0])
			}

			// A trusted key from the phone is installed under each identity.
			f.sendKey(f.phone, "alice-phone", f.device(), 3, true)
			waitFor(t, "alice's key", func() bool {
				s := c.snapshot()
				for _, ident := range identitiesOf(alice, f.device(), "alice-phone") {
					if s.remote[ident][3] == nil {
						return false
					}
				}
				return true
			})

			// The same key in the clear is dropped, reported once.
			f.sendKey(f.phone, "alice-phone", f.device(), 4, false)
			f.sendKey(f.phone, "alice-phone", f.device(), 5, false)
			waitFor(t, "the plaintext rejection", func() bool { return len(c.snapshot().rejected) == 1 })

			// The uncross-signed laptop joins: it gets no key of ours, and
			// its key is dropped as untrusted.
			lapDev := laptop.Machine().Client.DeviceID
			f.join(alice, lapDev, "alice-laptop")
			f.sendKey(laptop, "alice-laptop", lapDev, 1, true)
			waitFor(t, "the untrusted rejection", func() bool { return len(c.snapshot().rejected) == 2 })
			lapSince := ""
			if keys := receivedKeys(t, laptop, &lapSince); len(keys) != 0 {
				t.Fatalf("the uncross-signed laptop received our key: %v", keys)
			}

			// A device with no membership of its own sends a key for the
			// phone's membership.
			tablet := f.hs.Client(t, alice, alicePassword, "alice tablet")
			t.Cleanup(func() { _ = tablet.Close() })
			tabDev := tablet.Machine().Client.DeviceID
			f.sendKey(tablet, "alice-phone", f.device(), 2, true)
			waitFor(t, "the mismatch rejection", func() bool { return len(c.snapshot().rejected) == 3 })

			// The laptop's next drop is reported no more: once per device.
			f.sendKey(laptop, "alice-phone", f.device(), 6, true)
			f.sendKey(f.phone, "alice-phone", f.device(), 7, true)
			waitFor(t, "the phone's next key", func() bool {
				return c.snapshot().remote[string(alice)+":"+string(f.device())][7] != nil
			})
			s := c.snapshot()
			want := []rejection{
				{string(alice), string(f.device()), soranav1.MediaKeyRejectedReason_MEDIA_KEY_REJECTED_REASON_NOT_ENCRYPTED},
				{string(alice), string(lapDev), soranav1.MediaKeyRejectedReason_MEDIA_KEY_REJECTED_REASON_UNTRUSTED},
				{string(alice), string(tabDev), soranav1.MediaKeyRejectedReason_MEDIA_KEY_REJECTED_REASON_DEVICE_MISMATCH},
			}
			if !slices.Equal(s.rejected, want) {
				t.Fatalf("rejections = %+v, want %+v", s.rejected, want)
			}
			if s.remote[string(alice)+":"+string(f.device())][2] != nil || s.remote[string(alice)+":"+string(f.device())][6] != nil {
				t.Fatal("a key from another device was installed for the phone")
			}
			for _, ident := range identitiesOf(alice, lapDev, "alice-laptop") {
				if s.remote[ident] != nil {
					t.Fatalf("an untrusted key was installed for %s", ident)
				}
			}
		})
	}
}

// Sorana uses a new key 1 s after distributing it, shares a key younger
// than 10 s with a joiner instead of rotating, rotates for older keys and
// always on a leave, forgetting the leaver's keys.
func TestKeyRotation(t *testing.T) {
	f := newFixture(t, fixtureOptions{features: variants[0].features})
	at, c := f.answered()
	f.clk.Advance(999 * time.Millisecond)
	f.a.Flush()
	if s := c.snapshot(); len(s.active) != 0 {
		t.Fatalf("key used %v before 1 s", s.active)
	}
	f.clk.Advance(time.Millisecond)
	f.a.Flush()
	if s := c.snapshot(); !slices.Equal(s.active, []uint32{0}) {
		t.Fatalf("active = %v, want key 0 at 1 s", s.active)
	}

	// A joiner within 10 s shares key 0.
	f.clk.Advance(5 * time.Second)
	tablet := f.hs.Client(t, alice, alicePassword, "alice tablet")
	t.Cleanup(func() { _ = tablet.Close() })
	tabDev := tablet.Machine().Client.DeviceID
	f.join(alice, tabDev, "alice-tablet")
	waitFor(t, "the joiner", func() bool { return at.User(string(alice)+":"+string(tabDev)) == string(alice) })
	f.a.Flush()
	if s := c.snapshot(); !slices.Equal(s.installs, []uint32{0}) {
		t.Fatalf("installs = %v, want key 0 shared, not rotated", s.installs)
	}

	// After 10 s a joiner gets a new key, used 1 s later.
	f.clk.Advance(5 * time.Second)
	f.join(bob, "BOBDEV", "bob")
	waitFor(t, "rotation on join", func() bool { return len(c.snapshot().installs) == 2 })
	f.a.Flush()
	if s := c.snapshot(); s.installs[1] != 1 || len(s.active) != 1 {
		t.Fatalf("installs %v active %v", s.installs, s.active)
	}
	f.clk.Advance(time.Second)
	f.a.Flush()
	if s := c.snapshot(); !slices.Equal(s.active, []uint32{0, 1}) {
		t.Fatalf("active = %v, want key 1 a second after distribution", s.active)
	}

	// A leave rotates at once, even within 10 s, and forgets the leaver.
	f.leave(alice, tabDev, "alice-tablet")
	waitFor(t, "rotation on leave", func() bool { return len(c.snapshot().installs) == 3 })
	s := c.snapshot()
	for _, ident := range identitiesOf(alice, tabDev, "alice-tablet") {
		if !slices.Contains(s.forgotten, ident) {
			t.Fatalf("leaver identity %s not forgotten: %v", ident, s.forgotten)
		}
	}
}

// Sorana keeps its delayed leave alive every 10 s and leaves through it
// when the call ends; when the homeserver ends its membership, the
// Session ends with MEMBERSHIP_EXPIRED.
func TestDelayedLeave(t *testing.T) {
	for _, v := range variants {
		t.Run(v.name, func(t *testing.T) {
			f := newFixture(t, fixtureOptions{features: v.features, sticky: v.sticky})
			_, c := f.answered()
			waitFor(t, "our membership", func() bool { return len(f.ownWrites()) == 2 })
			for range 5 {
				f.clk.Advance(10 * time.Second)
				f.a.Flush()
				f.hs.FireDue()
			}
			if len(f.hs.Delayed()) != 1 {
				t.Fatal("the delayed leave fired although Sorana restarted it")
			}
			if s := c.snapshot(); len(s.ended) != 0 {
				t.Fatalf("ended %v", s.ended)
			}
			// The homeserver sends the leave for Sorana, as when the SFU it
			// was delegated to reports Sorana gone: the Session ends.
			f.hs.SendDelayedNow()
			waitFor(t, "the expiry", func() bool { return len(c.snapshot().ended) > 0 })
			if s := c.snapshot(); s.ended[0] != soranav1.SessionStateReason_SESSION_STATE_REASON_MEMBERSHIP_EXPIRED {
				t.Fatalf("ended %v", s.ended)
			}
		})
	}
	t.Run("call ends", func(t *testing.T) {
		f := newFixture(t, fixtureOptions{features: variants[0].features})
		_, c := f.answered()
		waitFor(t, "our membership", func() bool { return len(f.ownWrites()) == 2 })
		f.leave(alice, f.device(), "alice-phone")
		waitFor(t, "the end", func() bool { return len(c.snapshot().ended) > 0 })
		if s := c.snapshot(); s.ended[0] != soranav1.SessionStateReason_SESSION_STATE_REASON_CALL_ENDED {
			t.Fatalf("ended %v", s.ended)
		}
		// Sorana leaves by sending its delayed leave.
		waitFor(t, "our leave", func() bool { return len(f.hs.Delayed()) == 0 })
		sk := "_" + string(matrixtest.UserID) + "_" + string(f.self) + "_m.call"
		if got := string(f.hs.State(f.room, "org.matrix.msc3401.call.member", sk)); got != "{}" {
			t.Fatalf("our membership after leaving = %s", got)
		}
	})
}

// A leave of ours that a sync delivers after our join, but that the
// room's current state no longer holds, does not end the Session; the
// homeserver's real leave still does.
func TestSupersededOwnLeave(t *testing.T) {
	f := newFixture(t, fixtureOptions{features: variants[0].features})
	_, c := f.answered()
	waitFor(t, "our membership", func() bool { return len(f.ownWrites()) == 2 })
	sk := "_" + string(matrixtest.UserID) + "_" + string(f.self) + "_m.call"
	f.hs.SendStale(matrixtest.UserID, f.room, "org.matrix.msc3401.call.member", sk, map[string]any{})
	f.clk.Advance(time.Second)
	f.a.Flush()
	f.clk.Advance(time.Second)
	f.a.Flush()
	if s := c.snapshot(); len(s.ended) != 0 {
		t.Fatalf("a superseded leave ended the Session: %v", s.ended)
	}
	f.hs.SendDelayedNow()
	waitFor(t, "the expiry", func() bool { return len(c.snapshot().ended) > 0 })
	if s := c.snapshot(); s.ended[0] != soranav1.SessionStateReason_SESSION_STATE_REASON_MEMBERSHIP_EXPIRED {
		t.Fatalf("ended %v", s.ended)
	}
}

// With MSC4195 transports on both sides, Sorana subscribes on the
// caller's SFU and publishes on its homeserver's own, with tokens from
// its homeserver for the same member, and delegates its delayed leave to
// the homeserver.
func TestOwnHomeserverTransport(t *testing.T) {
	const ownSFU = "wss://sfu.example.org"
	const callerSFU = "wss://127.0.0.1:7881"
	f := newFixtureWith(t, fixtureOptions{features: variants[1].features, sticky: true}, func(f *fixture) {
		f.hs.SetTransports(map[string]any{"type": "livekit", "url": ownSFU})
		f.focus = map[string]any{"type": "livekit", "url": callerSFU}
	})
	at, _ := f.answered()
	byPurpose := map[livekit.Purpose]livekit.Endpoint{}
	for _, ep := range at.Endpoints {
		byPurpose[ep.Purpose] = ep
	}
	if len(at.Endpoints) != 2 || byPurpose[livekit.Subscribe].URL != callerSFU || byPurpose[livekit.Publish].URL != ownSFU {
		t.Fatalf("endpoints = %v, want subscribe on the caller's SFU and publish on our own", at.Endpoints)
	}
	reqs := f.hs.TokenRequests()
	if len(reqs) != 2 || len(f.jwt.Requests()) != 0 {
		t.Fatalf("homeserver token requests %v, JWT service requests %v", reqs, f.jwt.Requests())
	}
	urls := []any{reqs[0]["url"], reqs[1]["url"]}
	if !slices.Contains(urls, any(callerSFU)) || !slices.Contains(urls, any(ownSFU)) ||
		reqs[0]["member_id"] != reqs[1]["member_id"] || reqs[0]["slot_id"] != "m.call#ROOM" {
		t.Fatalf("token requests = %v", reqs)
	}
	waitFor(t, "our membership", func() bool { return len(f.ownWrites()) == 2 })
	leave := f.ownWrites()[0]
	ds := f.hs.Delegations()
	if len(ds) != 1 || ds[0]["delay_id"] != leave.DelayID || ds[0]["url"] != ownSFU ||
		ds[0]["member_id"] != reqs[0]["member_id"] || ds[0]["room_id"] != string(f.room) {
		t.Fatalf("delegations = %v, want our delayed leave %s on %s", ds, leave.DelayID, ownSFU)
	}
	var join map[string]any
	_ = json.Unmarshal(f.ownWrites()[1].Content, &join)
	tr, _ := join["transports"].(map[string]any)
	pub, _ := tr["published"].([]any)
	if len(pub) != 1 || pub[0].(map[string]any)["url"] != ownSFU {
		t.Fatalf("published transports = %v", tr)
	}
}

// A remote member's transport on a blocked address is never contacted.
func TestRemoteFocusGuarded(t *testing.T) {
	f := newFixtureWith(t, fixtureOptions{features: variants[0].features}, func(f *fixture) {
		f.focus = map[string]any{"type": "livekit", "livekit_service_url": "https://10.1.2.3/jwt"}
	})
	f.join(alice, f.device(), "alice-phone")
	waitFor(t, "the ring", func() bool { return f.host.ringCount() == 1 })
	sid := f.host.accept(0)
	waitFor(t, "the abandon", func() bool {
		f.host.mu.Lock()
		defer f.host.mu.Unlock()
		return slices.Contains(f.host.abandoned, sid)
	})
	if f.host.attachCount() != 0 {
		t.Fatal("attached through a blocked transport")
	}
}

// Without delayed events Sorana's membership carries an expiry and is
// renewed every 30 minutes.
func TestMembershipWithoutDelayedEvents(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	_, c := f.answered()
	waitFor(t, "our membership", func() bool { return len(f.ownWrites()) == 1 })
	w := f.ownWrites()[0]
	var content map[string]any
	_ = json.Unmarshal(w.Content, &content)
	if w.Delay != 0 || w.Type != "org.matrix.msc3401.call.member" || content["expires"] != float64(time.Hour.Milliseconds()) {
		t.Fatalf("join = %+v %s", w, w.Content)
	}
	f.clk.Advance(30 * time.Minute)
	waitFor(t, "the renewal", func() bool { return len(f.ownWrites()) == 2 })
	_ = json.Unmarshal(f.ownWrites()[1].Content, &content)
	if content["expires"] != float64((90 * time.Minute).Milliseconds()) {
		t.Fatalf("renewed expires = %v, want 90 min from creation", content["expires"])
	}
	if s := c.snapshot(); len(s.ended) != 0 {
		t.Fatalf("ended %v", s.ended)
	}
}

// The assistant's own other devices are not participants: when only they
// remain, the call has ended.
func TestOwnDevicesIgnored(t *testing.T) {
	f := newFixture(t, fixtureOptions{features: variants[0].features})
	at, c := f.answered()
	boot := f.hs.BootClient().DeviceID
	f.join(matrixtest.UserID, boot, "assistant-other")
	f.a.Flush()
	waitFor(t, "the other device", func() bool {
		return at.User(string(matrixtest.UserID)+":"+string(boot)) == string(matrixtest.UserID)
	})
	if at.Self != string(matrixtest.UserID) {
		t.Fatalf("Self = %q", at.Self)
	}
	f.leave(alice, f.device(), "alice-phone")
	waitFor(t, "the end", func() bool { return len(c.snapshot().ended) > 0 })
	if s := c.snapshot(); s.ended[0] != soranav1.SessionStateReason_SESSION_STATE_REASON_CALL_ENDED {
		t.Fatalf("ended %v", s.ended)
	}
}
