// Package matrixtest is a fake Matrix homeserver for tests. It serves the
// assistant's user and any users a test adds: password and token login,
// device keys, one-time and fallback keys, cross-signing keys, signature
// uploads, account data (secret storage), rooms with state, timeline and
// sticky events (MSC4354), /sync, to-device messages, delayed events
// (MSC4140), OpenID tokens and the MatrixRTC transport endpoints
// (MSC4143, MSC4195). It checks access tokens but little else a real
// homeserver enforces.
package matrixtest

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/crypto"
	"maunium.net/go/mautrix/crypto/cryptohelper"
	"maunium.net/go/mautrix/id"

	"drkr.io/sorana/internal/matrix"
)

// The assistant's user and its login secrets.
const (
	UserID     = id.UserID("@assistant:example.org")
	Password   = "correct horse battery staple"
	LoginToken = "sso-login-token"
)

// ServerName is the fake's server name.
const ServerName = "example.org"

// account is one user's server-side state.
type account struct {
	password    string
	devices     map[id.DeviceID]map[string]any
	otks        map[id.DeviceID]map[string]json.RawMessage
	fallback    map[id.DeviceID]map[string]json.RawMessage
	xsign       map[string]map[string]any // master_keys, self_signing_keys, user_signing_keys
	accountData map[string]json.RawMessage
}

func newAccount(password string) *account {
	return &account{
		password:    password,
		devices:     map[id.DeviceID]map[string]any{},
		otks:        map[id.DeviceID]map[string]json.RawMessage{},
		fallback:    map[id.DeviceID]map[string]json.RawMessage{},
		xsign:       map[string]map[string]any{},
		accountData: map[string]json.RawMessage{},
	}
}

type login struct {
	user   id.UserID
	device id.DeviceID
}

// room is a room's members, state and events.
type room struct {
	members map[id.UserID]bool
	state   map[string]map[string]any // by type and state key
	// events are the room's events in stream order.
	events []streamEvent
}

type streamEvent struct {
	pos int
	evt map[string]any
	// stickyUntil is set for sticky events.
	stickyUntil time.Time
}

type toDevice struct {
	pos int
	evt map[string]any
}

// delayed is a scheduled delayed event.
type delayed struct {
	id       string
	sender   login
	room     id.RoomID
	typ      string
	stateKey *string
	content  json.RawMessage
	sticky   time.Duration
	delay    time.Duration
	due      time.Time
}

// Write is an event a client sent: at once, or scheduled with a delay.
type Write struct {
	Sender   id.UserID
	Device   id.DeviceID
	Room     id.RoomID
	Type     string
	StateKey *string
	Content  json.RawMessage
	// Delay is the MSC4140 delay, DelayID the scheduled event's ID.
	Delay   time.Duration
	DelayID string
	// Sticky is the MSC4354 sticky duration.
	Sticky time.Duration
	// EventID is set for events sent at once.
	EventID id.EventID
}

// Homeserver is a fake homeserver.
type Homeserver struct {
	*httptest.Server

	mu          sync.Mutex
	now         func() time.Time
	nextID      int
	accounts    map[id.UserID]*account
	tokens      map[string]login
	names       map[id.DeviceID]string
	xsignWrites int // cross-signing key uploads
	ssssWrites  int // secret storage account data writes
	loggedOut   []id.DeviceID

	pos          int
	rooms        map[id.RoomID]*room
	inbox        map[login][]toDevice
	keyChanges   map[id.UserID]int
	features     map[string]bool
	delayedQueue map[string]*delayed
	writes       []Write
	transports   []map[string]any
	wellKnown    []map[string]any
	createRooms  int
	tokenReqs    []map[string]any
	delegations  []map[string]any
	openID       map[string]id.UserID
	// wake is closed and replaced whenever something syncs could return
	// is added.
	wake chan struct{}

	// boot is the existing device that set up cross-signing.
	boot *cryptohelper.CryptoHelper
}

// NewHomeserver starts a fake homeserver, closed when the test ends.
// Delayed and sticky events are supported until SetFeatures says
// otherwise.
func NewHomeserver(t testing.TB) *Homeserver {
	h := &Homeserver{
		now:          time.Now,
		accounts:     map[id.UserID]*account{UserID: newAccount(Password)},
		tokens:       map[string]login{},
		names:        map[id.DeviceID]string{},
		rooms:        map[id.RoomID]*room{},
		inbox:        map[login][]toDevice{},
		keyChanges:   map[id.UserID]int{},
		features:     map[string]bool{"org.matrix.msc4140": true, "org.matrix.msc4354": true},
		delayedQueue: map[string]*delayed{},
		openID:       map[string]id.UserID{},
		wake:         make(chan struct{}),
	}
	h.Server = httptest.NewServer(http.HandlerFunc(h.serve))
	t.Cleanup(func() {
		if h.boot != nil {
			_ = h.boot.Close()
		}
		h.CloseClientConnections()
		h.Close()
	})
	return h
}

// SetNow sets the clock that stamps events and times delayed events.
func (h *Homeserver) SetNow(now func() time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.now = now
}

// SetFeatures sets the unstable features /versions advertises; delayed
// and sticky events are honoured only when advertised.
func (h *Homeserver) SetFeatures(features ...string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.features = map[string]bool{}
	for _, f := range features {
		h.features[f] = true
	}
}

// SetTransports sets the RTC transports the homeserver offers (MSC4143).
func (h *Homeserver) SetTransports(ts ...map[string]any) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.transports = ts
}

// SetWellKnownFoci sets the LiveKit foci the client well-known served at
// the homeserver's URL names (org.matrix.msc4143.rtc_foci); none serves
// no well-known.
func (h *Homeserver) SetWellKnownFoci(foci ...map[string]any) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.wellKnown = foci
}

// CreateRoomRequests counts the createRoom requests made.
func (h *Homeserver) CreateRoomRequests() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.createRooms
}

// AddUser adds a user that logs in with password.
func (h *Homeserver) AddUser(user id.UserID, password string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.accounts[user] = newAccount(password)
}

// CreateRoom creates a room the members have joined, created by the
// first.
func (h *Homeserver) CreateRoom(members ...id.UserID) id.RoomID {
	return h.createRoom("", members)
}

// CreateSpace creates a space the members have joined, created by the
// first.
func (h *Homeserver) CreateSpace(members ...id.UserID) id.RoomID {
	return h.createRoom("m.space", members)
}

func (h *Homeserver) createRoom(typ string, members []id.UserID) id.RoomID {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.nextID++
	rid := id.RoomID(fmt.Sprintf("!room%d:%s", h.nextID, ServerName))
	r := &room{members: map[id.UserID]bool{}, state: map[string]map[string]any{}}
	h.rooms[rid] = r
	create := map[string]any{"room_version": "11"}
	if typ != "" {
		create["type"] = typ
	}
	b, _ := json.Marshal(create)
	empty := ""
	h.appendLocked(rid, login{user: members[0]}, "m.room.create", &empty, b, 0)
	for _, m := range members {
		r.members[m] = true
		sk := string(m)
		h.appendLocked(rid, login{user: m}, "m.room.member", &sk, json.RawMessage(`{"membership":"join"}`), 0)
	}
	return rid
}

// SendStale delivers a state event in the room's stream without making it
// the current state, as Synapse does when a sync carries an event that
// state resolution superseded.
func (h *Homeserver) SendStale(sender id.UserID, rid id.RoomID, typ, stateKey string, content any) {
	b, err := json.Marshal(content)
	if err != nil {
		panic(err)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	r := h.rooms[rid]
	k := typ + "\x00" + stateKey
	prev, had := r.state[k]
	h.appendLocked(rid, login{user: sender}, typ, &stateKey, b, 0)
	if had {
		r.state[k] = prev
	} else {
		delete(r.state, k)
	}
}

// Writes lists the events user sent, in order, including scheduled
// delayed events.
func (h *Homeserver) Writes(user id.UserID) []Write {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []Write
	for _, w := range h.writes {
		if w.Sender == user {
			out = append(out, w)
		}
	}
	return out
}

// Delayed lists the IDs of the delayed events still scheduled.
func (h *Homeserver) Delayed() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Sorted(maps.Keys(h.delayedQueue))
}

// FireDue sends every delayed event whose delay has elapsed.
func (h *Homeserver) FireDue() {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now()
	for _, k := range slices.Sorted(maps.Keys(h.delayedQueue)) {
		if d := h.delayedQueue[k]; !d.due.After(now) {
			h.sendDelayedLocked(d)
		}
	}
}

// SendDelayedNow sends every scheduled delayed event at once, as a
// homeserver does when the SFU it was delegated to reports the member
// gone.
func (h *Homeserver) SendDelayedNow() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, k := range slices.Sorted(maps.Keys(h.delayedQueue)) {
		h.sendDelayedLocked(h.delayedQueue[k])
	}
}

// State is the content of a room's state event, nil if unset.
func (h *Homeserver) State(rid id.RoomID, typ, stateKey string) json.RawMessage {
	h.mu.Lock()
	defer h.mu.Unlock()
	r := h.rooms[rid]
	if r == nil || r.state[typ+"\x00"+stateKey] == nil {
		return nil
	}
	c, _ := r.state[typ+"\x00"+stateKey]["content"].(json.RawMessage)
	return c
}

// TokenRequests lists the MSC4195 get_token requests.
func (h *Homeserver) TokenRequests() []map[string]any {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.tokenReqs)
}

// Delegations lists the delegate_delayed_leave requests.
func (h *Homeserver) Delegations() []map[string]any {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.delegations)
}

// OpenIDUser is the user an OpenID token was issued to.
func (h *Homeserver) OpenIDUser(token string) id.UserID {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.openID[token]
}

// BootstrapCrossSigning logs in an existing device of the user, the way a
// Matrix client the user already runs would, and sets up cross-signing
// and secret storage from it. It returns the recovery key and resets the
// write counters.
func (h *Homeserver) BootstrapCrossSigning(t testing.TB) string {
	t.Helper()
	ch := h.Client(t, UserID, Password, "existing client")
	h.boot = ch
	rk, err := ch.Machine().GenerateAndVerifyWithRecoveryKey(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	h.mu.Lock()
	h.xsignWrites, h.ssssWrites = 0, 0
	h.mu.Unlock()
	return rk
}

// Client logs in a new device of user and sets up its crypto. The caller
// closes it.
func (h *Homeserver) Client(t testing.TB, user id.UserID, password, deviceName string) *cryptohelper.CryptoHelper {
	t.Helper()
	ctx := context.Background()
	cli, err := mautrix.NewClient(h.URL, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cli.Login(ctx, &mautrix.ReqLogin{
		Type:                     mautrix.AuthTypePassword,
		Identifier:               mautrix.UserIdentifier{Type: mautrix.IdentifierTypeUser, User: string(user)},
		Password:                 password,
		InitialDeviceDisplayName: deviceName,
		StoreCredentials:         true,
	}); err != nil {
		t.Fatal(err)
	}
	db, err := matrix.OpenStore(filepath.Join(t.TempDir(), "client.db"))
	if err != nil {
		t.Fatal(err)
	}
	ch, err := cryptohelper.NewCryptoHelper(cli, []byte("client pickle key"), db)
	if err != nil {
		t.Fatal(err)
	}
	if err := ch.Init(ctx); err != nil {
		t.Fatal(err)
	}
	return ch
}

// ReplaceCrossSigning publishes new cross-signing keys from the bootstrap
// device without updating secret storage, as a client that reset
// cross-signing but not recovery would. It resets the write counters.
func (h *Homeserver) ReplaceCrossSigning(t testing.TB) {
	t.Helper()
	mach := h.boot.Machine()
	keys, err := mach.GenerateCrossSigningKeys()
	if err != nil {
		t.Fatal(err)
	}
	if err := mach.PublishCrossSigningKeys(context.Background(), keys, nil); err != nil {
		t.Fatal(err)
	}
	h.mu.Lock()
	h.xsignWrites, h.ssssWrites = 0, 0
	h.mu.Unlock()
}

// CrossSigningWrites counts cross-signing key uploads and secret storage
// writes since the last bootstrap or replacement.
func (h *Homeserver) CrossSigningWrites() (keyUploads, ssssWrites int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.xsignWrites, h.ssssWrites
}

// LoggedIn reports whether the device has a live access token.
func (h *Homeserver) LoggedIn(dev id.DeviceID) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, l := range h.tokens {
		if l.device == dev {
			return true
		}
	}
	return false
}

// LoggedOut lists the devices logged out, in order.
func (h *Homeserver) LoggedOut() []id.DeviceID {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]id.DeviceID(nil), h.loggedOut...)
}

// DeviceName is the display name the device logged in with.
func (h *Homeserver) DeviceName(dev id.DeviceID) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.names[dev]
}

// BootMachine is the Olm machine of the bootstrap device, which holds the
// user's cross-signing keys.
func (h *Homeserver) BootMachine() *crypto.OlmMachine { return h.boot.Machine() }

// BootClient is the bootstrap device's client.
func (h *Homeserver) BootClient() *mautrix.Client { return h.boot.Machine().Client }

// notifyLocked wakes waiting syncs.
func (h *Homeserver) notifyLocked() {
	close(h.wake)
	h.wake = make(chan struct{})
}

// appendLocked adds an event to the room's stream.
func (h *Homeserver) appendLocked(rid id.RoomID, from login, typ string, stateKey *string, content json.RawMessage, sticky time.Duration) id.EventID {
	r := h.rooms[rid]
	h.nextID++
	h.pos++
	eid := id.EventID(fmt.Sprintf("$ev%d", h.nextID))
	now := h.now()
	evt := map[string]any{
		"type": typ, "sender": from.user, "event_id": eid, "origin_server_ts": now.UnixMilli(),
		"content": content, "room_id": rid,
	}
	if stateKey != nil {
		evt["state_key"] = *stateKey
		r.state[typ+"\x00"+*stateKey] = evt
	}
	se := streamEvent{pos: h.pos, evt: evt}
	if sticky > 0 {
		evt["msc4354_sticky"] = map[string]any{"duration_ms": sticky.Milliseconds()}
		se.stickyUntil = now.Add(sticky)
	}
	r.events = append(r.events, se)
	h.notifyLocked()
	return eid
}

func (h *Homeserver) sendDelayedLocked(d *delayed) {
	delete(h.delayedQueue, d.id)
	if h.rooms[d.room] == nil {
		return
	}
	h.appendLocked(d.room, d.sender, d.typ, d.stateKey, d.content, d.sticky)
}

func (h *Homeserver) serve(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "M_BAD_JSON")
		return
	}
	segs := segments(r.URL)
	if r.URL.Path == "/.well-known/matrix/client" && h.wellKnown != nil {
		writeJSON(w, map[string]any{"m.homeserver": map[string]any{"base_url": h.URL}, "org.matrix.msc4143.rtc_foci": h.wellKnown})
		return
	}
	if len(segs) < 3 || segs[0] != "_matrix" || segs[1] != "client" {
		writeErr(w, http.StatusNotFound, "M_UNRECOGNIZED")
		return
	}
	if len(segs) == 3 && segs[2] == "versions" {
		writeJSON(w, map[string]any{"versions": []string{"v1.11", "v1.12"}, "unstable_features": h.features})
		return
	}
	version, path := segs[2], segs[3:]
	if version == "v3" && len(path) == 1 && path[0] == "login" && r.Method == http.MethodPost {
		h.login(w, body)
		return
	}
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	who, ok := h.tokens[token]
	if !ok {
		writeErr(w, http.StatusUnauthorized, "M_UNKNOWN_TOKEN")
		return
	}
	acct := h.accounts[who.user]
	p := strings.Join(path, "/")
	switch {
	case version == "v3" && p == "sync":
		h.mu.Unlock()
		h.sync(w, r, who)
		h.mu.Lock()
	case version == "v3" && p == "logout" && r.Method == http.MethodPost:
		delete(h.tokens, token)
		delete(acct.devices, who.device)
		h.loggedOut = append(h.loggedOut, who.device)
		writeJSON(w, map[string]any{})
	case version == "v3" && p == "keys/upload":
		h.uploadKeys(w, who, body)
	case version == "v3" && p == "keys/query":
		h.queryKeys(w, who, body)
	case version == "v3" && p == "keys/claim":
		h.claimKeys(w, body)
	case version == "v3" && p == "keys/device_signing/upload":
		h.uploadCrossSigning(w, who, body)
	case version == "v3" && p == "keys/signatures/upload":
		h.uploadSignatures(w, body)
	case version == "v3" && len(path) >= 3 && path[0] == "user" && path[1] == string(who.user) && path[2] == "filter":
		writeJSON(w, map[string]any{"filter_id": "1"})
	case version == "v3" && len(path) == 4 && path[0] == "user" && path[1] == string(who.user) && path[2] == "account_data":
		h.accountDataReq(w, acct, r.Method, path[3], body)
	case version == "v3" && len(path) == 4 && path[0] == "user" && path[1] == string(who.user) && path[2] == "openid":
		h.nextID++
		tok := fmt.Sprintf("openid-%d", h.nextID)
		h.openID[tok] = who.user
		writeJSON(w, map[string]any{"access_token": tok, "token_type": "Bearer", "matrix_server_name": ServerName, "expires_in": 3600})
	case version == "v3" && p == "joined_rooms" && r.Method == http.MethodGet:
		rooms := []id.RoomID{}
		for rid, rm := range h.rooms {
			if rm.members[who.user] {
				rooms = append(rooms, rid)
			}
		}
		slices.Sort(rooms)
		writeJSON(w, map[string]any{"joined_rooms": rooms})
	case version == "v3" && p == "createRoom" && r.Method == http.MethodPost:
		h.createRooms++
		writeErr(w, http.StatusForbidden, "M_FORBIDDEN")
	case version == "v3" && len(path) == 3 && path[0] == "sendToDevice":
		h.sendToDevice(w, who, path[1], body)
	case version == "v3" && len(path) >= 3 && path[0] == "rooms":
		h.roomReq(w, r, who, path, body)
	case version == "unstable" && len(path) == 3 && path[0] == "org.matrix.msc4140" && path[1] == "delayed_events":
		h.updateDelayed(w, who, path[2], body)
	case p == "rtc/transports" && version == "v1":
		if h.transports == nil {
			writeErr(w, http.StatusNotFound, "M_UNRECOGNIZED")
			return
		}
		// As Synapse: the stable endpoint's field is "transports".
		writeJSON(w, map[string]any{"transports": h.transports})
	case p == "rtc/livekit/get_token" && version == "v1":
		var req map[string]any
		_ = json.Unmarshal(body, &req)
		req["user_id"] = who.user
		h.tokenReqs = append(h.tokenReqs, req)
		writeJSON(w, map[string]any{"jwt": fmt.Sprintf("hs-jwt-%v", req["member_id"])})
	case p == "rtc/livekit/delegate_delayed_leave" && version == "v1":
		var req map[string]any
		_ = json.Unmarshal(body, &req)
		h.delegations = append(h.delegations, req)
		writeJSON(w, map[string]any{})
	default:
		writeErr(w, http.StatusNotFound, "M_UNRECOGNIZED")
	}
}

// segments splits u's path into unescaped segments.
func segments(u *url.URL) []string {
	raw := strings.Split(strings.TrimPrefix(u.EscapedPath(), "/"), "/")
	for i, s := range raw {
		if v, err := url.PathUnescape(s); err == nil {
			raw[i] = v
		}
	}
	return raw
}

func (h *Homeserver) login(w http.ResponseWriter, body []byte) {
	var req mautrix.ReqLogin
	if err := json.Unmarshal(body, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "M_BAD_JSON")
		return
	}
	user := id.UserID(req.Identifier.User)
	if !strings.HasPrefix(string(user), "@") {
		user = id.UserID("@" + string(user) + ":" + ServerName)
	}
	ok := false
	switch req.Type {
	case mautrix.AuthTypePassword:
		a := h.accounts[user]
		ok = a != nil && req.Password == a.password
	case mautrix.AuthTypeToken:
		user, ok = UserID, req.Token == LoginToken
	}
	if !ok {
		writeErr(w, http.StatusForbidden, "M_FORBIDDEN")
		return
	}
	h.nextID++
	dev := id.DeviceID(fmt.Sprintf("DEVICE%d", h.nextID))
	token := fmt.Sprintf("token-%d", h.nextID)
	h.tokens[token] = login{user: user, device: dev}
	h.names[dev] = req.InitialDeviceDisplayName
	writeJSON(w, mautrix.RespLogin{AccessToken: token, DeviceID: dev, UserID: user})
}

// sync serves /sync: the full state and sticky events without a since
// token, else the events after it, waiting up to the timeout for some.
func (h *Homeserver) sync(w http.ResponseWriter, r *http.Request, who login) {
	q := r.URL.Query()
	since := -1
	if s := q.Get("since"); s != "" {
		since, _ = strconv.Atoi(s)
	}
	timeout, _ := strconv.Atoi(q.Get("timeout"))
	deadline := time.NewTimer(time.Duration(timeout) * time.Millisecond)
	defer deadline.Stop()
	for {
		h.mu.Lock()
		resp, fresh := h.syncLocked(who, since)
		wake := h.wake
		h.mu.Unlock()
		if fresh || timeout == 0 {
			writeJSON(w, resp)
			return
		}
		select {
		case <-wake:
		case <-deadline.C:
			timeout = 0
		case <-r.Context().Done():
			return
		}
	}
}

func (h *Homeserver) syncLocked(who login, since int) (map[string]any, bool) {
	now := h.now()
	fresh := false
	join := map[id.RoomID]any{}
	for rid, r := range h.rooms {
		if !r.members[who.user] {
			continue
		}
		var state, timeline, sticky []map[string]any
		if since < 0 {
			for _, k := range slices.Sorted(maps.Keys(r.state)) {
				state = append(state, r.state[k])
			}
			for i, e := range r.events {
				if !e.stickyUntil.IsZero() && e.stickyUntil.After(now) {
					sticky = append(sticky, e.evt)
				}
				// The recent timeline, as the default filter's limit.
				if i >= len(r.events)-50 {
					timeline = append(timeline, e.evt)
				}
			}
		} else {
			for _, e := range r.events {
				if e.pos > since {
					timeline = append(timeline, e.evt)
				}
			}
		}
		if since < 0 || len(timeline) > 0 {
			fresh = fresh || len(timeline) > 0
			room := map[string]any{
				"state":    map[string]any{"events": nonNil(state)},
				"timeline": map[string]any{"events": nonNil(timeline)},
			}
			if len(sticky) > 0 {
				room["msc4354_sticky"] = map[string]any{"events": sticky}
			}
			join[rid] = room
		}
	}
	var events []map[string]any
	for _, m := range h.inbox[who] {
		events = append(events, m.evt)
	}
	delete(h.inbox, who)
	fresh = fresh || len(events) > 0
	var changed []id.UserID
	if since >= 0 {
		for u, p := range h.keyChanges {
			if p > since {
				changed = append(changed, u)
			}
		}
		fresh = fresh || len(changed) > 0
	}
	otks := len(h.accounts[who.user].otks[who.device])
	return map[string]any{
		"next_batch":                 strconv.Itoa(h.pos),
		"rooms":                      map[string]any{"join": join},
		"to_device":                  map[string]any{"events": nonNil(events)},
		"device_lists":               map[string]any{"changed": nonNil(changed)},
		"device_one_time_keys_count": map[string]int{"signed_curve25519": otks},
		"device_unused_fallback_key_types": func() []string {
			if len(h.accounts[who.user].fallback[who.device]) > 0 {
				return []string{"signed_curve25519"}
			}
			return []string{}
		}(),
	}, fresh || since < 0
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func (h *Homeserver) roomReq(w http.ResponseWriter, r *http.Request, who login, path []string, body []byte) {
	rid := id.RoomID(path[1])
	rm := h.rooms[rid]
	if rm == nil || !rm.members[who.user] {
		writeErr(w, http.StatusForbidden, "M_FORBIDDEN")
		return
	}
	switch {
	case path[2] == "joined_members" && r.Method == http.MethodGet:
		joined := map[id.UserID]any{}
		for u := range rm.members {
			joined[u] = map[string]any{}
		}
		writeJSON(w, map[string]any{"joined": joined})
	case path[2] == "state" && r.Method == http.MethodGet && len(path) >= 4:
		c, _ := rm.state[path[3]+"\x00"+strings.Join(path[4:], "/")]["content"].(json.RawMessage)
		if c == nil {
			writeErr(w, http.StatusNotFound, "M_NOT_FOUND")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(c)
	case path[2] == "state" && r.Method == http.MethodPut && len(path) >= 4:
		sk := ""
		if len(path) >= 5 {
			sk = strings.Join(path[4:], "/")
		}
		h.send(w, r, who, rid, path[3], &sk, body)
	case path[2] == "send" && r.Method == http.MethodPut && len(path) == 5:
		h.send(w, r, who, rid, path[3], nil, body)
	default:
		writeErr(w, http.StatusNotFound, "M_UNRECOGNIZED")
	}
}

// send handles a state or message event, delayed or sticky per the query.
func (h *Homeserver) send(w http.ResponseWriter, r *http.Request, who login, rid id.RoomID, typ string, stateKey *string, body []byte) {
	q := r.URL.Query()
	var delay, sticky time.Duration
	if v := q.Get("org.matrix.msc4140.delay"); v != "" && h.features["org.matrix.msc4140"] {
		ms, _ := strconv.Atoi(v)
		delay = time.Duration(ms) * time.Millisecond
	}
	if v := q.Get("org.matrix.msc4354.sticky_duration_ms"); v != "" && h.features["org.matrix.msc4354"] {
		ms, _ := strconv.Atoi(v)
		sticky = min(time.Duration(ms)*time.Millisecond, time.Hour)
	}
	wr := Write{Sender: who.user, Device: who.device, Room: rid, Type: typ, StateKey: stateKey,
		Content: json.RawMessage(slices.Clone(body)), Delay: delay, Sticky: sticky}
	if delay > 0 {
		h.nextID++
		d := &delayed{
			id: fmt.Sprintf("delay%d", h.nextID), sender: who, room: rid, typ: typ, stateKey: stateKey,
			content: wr.Content, sticky: sticky, delay: delay, due: h.now().Add(delay),
		}
		h.delayedQueue[d.id] = d
		wr.DelayID = d.id
		h.writes = append(h.writes, wr)
		writeJSON(w, map[string]any{"delay_id": d.id})
		return
	}
	wr.EventID = h.appendLocked(rid, who, typ, stateKey, wr.Content, sticky)
	h.writes = append(h.writes, wr)
	writeJSON(w, map[string]any{"event_id": wr.EventID})
}

// Send sends an event as a user's device directly, as another client
// would. stateKey nil sends a message event.
func (h *Homeserver) Send(sender id.UserID, device id.DeviceID, rid id.RoomID, typ string, stateKey *string, content any, sticky time.Duration) id.EventID {
	b, err := json.Marshal(content)
	if err != nil {
		panic(err)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.appendLocked(rid, login{user: sender, device: device}, typ, stateKey, b, sticky)
}

func (h *Homeserver) updateDelayed(w http.ResponseWriter, who login, delayID string, body []byte) {
	var req struct {
		Action string `json:"action"`
	}
	_ = json.Unmarshal(body, &req)
	d := h.delayedQueue[delayID]
	if d == nil || d.sender.user != who.user {
		writeErr(w, http.StatusNotFound, "M_NOT_FOUND")
		return
	}
	switch req.Action {
	case "restart":
		d.due = h.now().Add(d.delay)
	case "send":
		h.sendDelayedLocked(d)
	case "cancel":
		delete(h.delayedQueue, delayID)
	default:
		writeErr(w, http.StatusBadRequest, "M_INVALID_PARAM")
		return
	}
	writeJSON(w, map[string]any{})
}

func (h *Homeserver) sendToDevice(w http.ResponseWriter, from login, typ string, body []byte) {
	var req struct {
		Messages map[id.UserID]map[string]json.RawMessage `json:"messages"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "M_BAD_JSON")
		return
	}
	h.pos++
	for user, devs := range req.Messages {
		a := h.accounts[user]
		if a == nil {
			continue
		}
		for dev, content := range devs {
			evt := map[string]any{"type": typ, "sender": from.user, "content": content}
			targets := []id.DeviceID{id.DeviceID(dev)}
			if dev == "*" {
				targets = slices.Collect(maps.Keys(a.devices))
			}
			for _, d := range targets {
				l := login{user: user, device: d}
				h.inbox[l] = append(h.inbox[l], toDevice{pos: h.pos, evt: evt})
			}
		}
	}
	h.notifyLocked()
	writeJSON(w, map[string]any{})
}

func (h *Homeserver) uploadKeys(w http.ResponseWriter, who login, body []byte) {
	var req struct {
		DeviceKeys   map[string]any             `json:"device_keys"`
		OneTimeKeys  map[string]json.RawMessage `json:"one_time_keys"`
		FallbackKeys map[string]json.RawMessage `json:"fallback_keys"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "M_BAD_JSON")
		return
	}
	a := h.accounts[who.user]
	if req.DeviceKeys != nil {
		a.devices[who.device] = req.DeviceKeys
		h.keyChangedLocked(who.user)
	}
	if a.otks[who.device] == nil {
		a.otks[who.device] = map[string]json.RawMessage{}
	}
	maps.Copy(a.otks[who.device], req.OneTimeKeys)
	if len(req.FallbackKeys) > 0 {
		a.fallback[who.device] = req.FallbackKeys
	}
	writeJSON(w, map[string]any{"one_time_key_counts": map[string]int{"signed_curve25519": len(a.otks[who.device])}})
}

func (h *Homeserver) keyChangedLocked(user id.UserID) {
	h.pos++
	h.keyChanges[user] = h.pos
	h.notifyLocked()
}

func (h *Homeserver) queryKeys(w http.ResponseWriter, who login, body []byte) {
	var req struct {
		DeviceKeys map[id.UserID][]id.DeviceID `json:"device_keys"`
	}
	_ = json.Unmarshal(body, &req)
	devices := map[id.UserID]any{}
	xsign := map[string]map[id.UserID]any{}
	for user, want := range req.DeviceKeys {
		a := h.accounts[user]
		if a == nil {
			continue
		}
		ds := map[id.DeviceID]any{}
		for d, k := range a.devices {
			if len(want) == 0 || slices.Contains(want, d) {
				ds[d] = k
			}
		}
		devices[user] = ds
		for kind, key := range a.xsign {
			if kind == "user_signing_keys" && user != who.user {
				continue
			}
			if xsign[kind] == nil {
				xsign[kind] = map[id.UserID]any{}
			}
			xsign[kind][user] = key
		}
	}
	resp := map[string]any{"device_keys": devices, "failures": map[string]any{}}
	for kind, keys := range xsign {
		resp[kind] = keys
	}
	writeJSON(w, resp)
}

func (h *Homeserver) claimKeys(w http.ResponseWriter, body []byte) {
	var req struct {
		OneTimeKeys map[id.UserID]map[id.DeviceID]string `json:"one_time_keys"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "M_BAD_JSON")
		return
	}
	out := map[id.UserID]map[id.DeviceID]map[string]json.RawMessage{}
	for user, devs := range req.OneTimeKeys {
		a := h.accounts[user]
		if a == nil {
			continue
		}
		for dev := range devs {
			var keyID string
			var key json.RawMessage
			if ks := a.otks[dev]; len(ks) > 0 {
				keyID = slices.Sorted(maps.Keys(ks))[0]
				key = ks[keyID]
				delete(ks, keyID)
			} else if fb := a.fallback[dev]; len(fb) > 0 {
				keyID = slices.Sorted(maps.Keys(fb))[0]
				key = fb[keyID]
			} else {
				continue
			}
			if out[user] == nil {
				out[user] = map[id.DeviceID]map[string]json.RawMessage{}
			}
			out[user][dev] = map[string]json.RawMessage{keyID: key}
		}
	}
	writeJSON(w, map[string]any{"one_time_keys": out, "failures": map[string]any{}})
}

func (h *Homeserver) uploadCrossSigning(w http.ResponseWriter, who login, body []byte) {
	var req map[string]json.RawMessage
	if err := json.Unmarshal(body, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "M_BAD_JSON")
		return
	}
	a := h.accounts[who.user]
	for field, kind := range map[string]string{
		"master_key":       "master_keys",
		"self_signing_key": "self_signing_keys",
		"user_signing_key": "user_signing_keys",
	} {
		var key map[string]any
		if err := json.Unmarshal(req[field], &key); err != nil || key == nil {
			writeErr(w, http.StatusBadRequest, "M_BAD_JSON")
			return
		}
		a.xsign[kind] = key
	}
	if who.user == UserID {
		h.xsignWrites++
	}
	h.keyChangedLocked(who.user)
	writeJSON(w, map[string]any{})
}

// uploadSignatures merges uploaded signatures into the signed device or
// master key.
func (h *Homeserver) uploadSignatures(w http.ResponseWriter, body []byte) {
	var req map[id.UserID]map[string]map[string]any
	if err := json.Unmarshal(body, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "M_BAD_JSON")
		return
	}
	for user, signedKeys := range req {
		a := h.accounts[user]
		if a == nil {
			writeErr(w, http.StatusBadRequest, "M_INVALID_PARAM")
			return
		}
		for keyID, signed := range signedKeys {
			target := a.devices[id.DeviceID(keyID)]
			if master := a.xsign["master_keys"]; target == nil && master != nil {
				if keys, _ := master["keys"].(map[string]any); keys["ed25519:"+keyID] != nil {
					target = master
				}
			}
			if target == nil {
				writeErr(w, http.StatusBadRequest, "M_INVALID_PARAM")
				return
			}
			sigs, _ := target["signatures"].(map[string]any)
			if sigs == nil {
				sigs = map[string]any{}
				target["signatures"] = sigs
			}
			newSigs, _ := signed["signatures"].(map[string]any)
			for signer, s := range newSigs {
				mine, _ := sigs[signer].(map[string]any)
				if mine == nil {
					mine = map[string]any{}
					sigs[signer] = mine
				}
				newMine, _ := s.(map[string]any)
				maps.Copy(mine, newMine)
			}
		}
		h.keyChangedLocked(user)
	}
	writeJSON(w, map[string]any{"failures": map[string]any{}})
}

func (h *Homeserver) accountDataReq(w http.ResponseWriter, a *account, method, typ string, body []byte) {
	switch method {
	case http.MethodGet:
		data, ok := a.accountData[typ]
		if !ok {
			writeErr(w, http.StatusNotFound, "M_NOT_FOUND")
			return
		}
		_, _ = w.Write(data)
	case http.MethodPut:
		a.accountData[typ] = json.RawMessage(body)
		if a == h.accounts[UserID] && (strings.HasPrefix(typ, "m.secret_storage.") || strings.HasPrefix(typ, "m.cross_signing.")) {
			h.ssssWrites++
		}
		writeJSON(w, map[string]any{})
	default:
		writeErr(w, http.StatusMethodNotAllowed, "M_UNRECOGNIZED")
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"errcode": code, "error": code})
}
