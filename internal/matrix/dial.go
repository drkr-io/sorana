package matrix

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/id"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/clock"
	"drkr.io/sorana/internal/telemetry"
)

// dialRingLifetime is how long an outbound call rings.
const dialRingLifetime = 60 * time.Second

// Dial is an outbound call the Agent places. Exactly one of User and Room
// is set.
type Dial struct {
	// SessionID is the Session the call becomes once answered.
	SessionID string
	// User is a Matrix user ID, called in the one direct room with them.
	User string
	// Room is an allow-listed Matrix room ID.
	Room string
	// Language is the call's BCP 47 language; empty for the default.
	Language string
}

// DialResult is what became of a Dial.
type DialResult struct {
	Outcome soranav1.CallDialOutcome
	// Message is a detail for refused and error outcomes; it never holds
	// a user or room ID.
	Message string
}

func refused(msg string) DialResult {
	return DialResult{Outcome: soranav1.CallDialOutcome_CALL_DIAL_OUTCOME_REFUSED, Message: msg}
}

func dialError(msg string) DialResult {
	return DialResult{Outcome: soranav1.CallDialOutcome_CALL_DIAL_OUTCOME_ERROR, Message: msg}
}

// dialState is an outbound call ringing its callee.
type dialState struct {
	// rings are our ring events, which a decline refers to.
	rings []id.EventID
	timer clock.Timer
}

// Dial places an outbound call: it writes Sorana's membership in the
// destination room's call and rings the callee for 60 s. Rooms are never
// created. Once the callee joins, the call attaches under d.SessionID
// like an accepted call; if they decline, the ring times out or the call
// is cancelled, the Host's Abandon reports why. It returns once the ring
// is sent or the dial failed; each homeserver request it makes is
// bounded.
func (a *Adapter) Dial(d Dial) DialResult {
	res := make(chan DialResult, 1)
	select {
	case <-a.stopped:
		return dialError("the Matrix adapter is not running")
	default:
	}
	a.post(func() { res <- a.onDial(d) })
	select {
	case r := <-res:
		return r
	case <-a.stopped:
		select {
		case r := <-res:
			return r
		default:
			return dialError("the Matrix adapter is not running")
		}
	}
}

// CancelDial ends a ringing outbound call at the Agent's request; the
// Host's Abandon reports it with reason agent_hangup.
func (a *Adapter) CancelDial(sessionID string) {
	a.post(func() {
		for _, c := range a.calls {
			if c.dial != nil && c.sessionID == sessionID {
				a.endDial(c, soranav1.SessionStateReason_SESSION_STATE_REASON_AGENT_HANGUP)
				return
			}
		}
	})
}

func (a *Adapter) onDial(d Dial) DialResult {
	if a.closing {
		return dialError("the Matrix adapter is shutting down")
	}
	room, callee, res := a.dialRoom(d)
	if res.Outcome != soranav1.CallDialOutcome_CALL_DIAL_OUTCOME_UNSPECIFIED {
		return res
	}
	for _, c := range a.roomCalls(room) {
		if c.state != idle || len(a.remoteUsers(c)) > 0 {
			return DialResult{Outcome: soranav1.CallDialOutcome_CALL_DIAL_OUTCOME_ALREADY_IN_CALL,
				Message: "a call in the room is already ringing or running"}
		}
	}
	if len(a.dialFoci) == 0 {
		ctx, cancel := a.request()
		a.dialFoci = dialTransports(ctx, a.cli, a.own)
		cancel()
		if len(a.dialFoci) == 0 {
			return dialError("the homeserver offers no MatrixRTC transport for our media")
		}
	}
	c := a.callFor(room, roomSlot)
	c.gen++
	c.state, c.waiting, c.over = attaching, true, true
	c.sessionID, c.language, c.caller = d.SessionID, d.Language, callee
	f := a.dialFoci[0]
	if f.URL == "" && f.Alias == "" {
		f.Alias = string(room) // a JWT service's LiveKit room is the Matrix room
	}
	c.own = a.newOwn(attachPlan{pub: f})
	if err := a.join(c); err != nil {
		a.log.Warn("cannot write our call membership; not dialling", "room", telemetry.Identifier(room), "err", err)
		a.resetDial(c)
		return dialError("cannot join the call")
	}
	ds := &dialState{}
	c.dial = ds
	if err := a.sendRings(c, ds); err != nil {
		a.log.Warn("cannot send the ring; not dialling", "room", telemetry.Identifier(room), "err", err)
		a.leave(c)
		c.dial = nil
		a.resetDial(c)
		return dialError("cannot send the ring")
	}
	ds.timer = a.after(dialRingLifetime, func() {
		if c.dial == ds && c.waiting {
			a.log.Info("the dialled call was not answered", "session_id", c.sessionID)
			a.endDial(c, soranav1.SessionStateReason_SESSION_STATE_REASON_RING_TIMEOUT)
		}
	})
	a.log.Info("dialling", "room", telemetry.Identifier(room), "session_id", c.sessionID)
	return DialResult{Outcome: soranav1.CallDialOutcome_CALL_DIAL_OUTCOME_RINGING}
}

// resetDial returns a dial that placed no call to idle.
func (a *Adapter) resetDial(c *call) {
	c.gen++
	c.own = nil
	c.state, c.waiting, c.sessionID, c.caller = idle, false, "", ""
	a.review(c)
}

// dialRoom resolves the destination: the one direct room with an
// allow-listed user, or an allow-listed room. callee is the user, or ""
// for a room, where the first allow-listed user to join answers.
func (a *Adapter) dialRoom(d Dial) (room id.RoomID, callee id.UserID, res DialResult) {
	ctx, cancel := a.request()
	defer cancel()
	switch {
	case d.Room != "" && d.User == "":
		room = id.RoomID(d.Room)
		if !a.allowRooms[room] {
			return "", "", refused("the room is not allow-listed")
		}
		if _, err := a.cli.JoinedMembers(ctx, room); err != nil {
			a.log.Warn("cannot read an allow-listed room's members; not dialling", "room", telemetry.Identifier(room), "err", err)
			return "", "", refused("the assistant is not in the room")
		}
		return room, "", res
	case d.User != "" && d.Room == "":
		user := id.UserID(d.User)
		if _, _, err := user.Parse(); err != nil {
			return "", "", refused("matrix_user is not a Matrix user ID")
		}
		if user == a.self() || !a.allowUsers[user] {
			return "", "", refused("the user is not allow-listed")
		}
		joined, err := a.cli.JoinedRooms(ctx)
		if err != nil {
			a.log.Warn("cannot list our rooms; not dialling", "err", err)
			return "", "", dialError("cannot list the assistant's rooms")
		}
		var direct []id.RoomID
		for _, r := range joined.JoinedRooms {
			if ok, err := a.isDirect(ctx, r, user); err == nil && ok {
				direct = append(direct, r)
			}
		}
		switch len(direct) {
		case 0:
			return "", "", refused("no direct room with the user; rooms are never created")
		case 1:
			return direct[0], user, res
		default:
			return "", "", refused("several direct rooms with the user")
		}
	}
	return "", "", refused("call.dial needs either matrix_user or matrix_room")
}

// sendRings sends the ring in the current and the legacy format, as
// Matrix clients read either; the current one must succeed.
func (a *Adapter) sendRings(c *call, ds *dialState) error {
	mentions := map[string]any{"room": true}
	if c.caller != "" {
		mentions = map[string]any{"user_ids": []id.UserID{c.caller}}
	}
	ctx, cancel := a.request()
	defer cancel()
	content := map[string]any{
		"m.mentions":        mentions,
		"notification_type": "ring",
		"sender_ts":         a.clk.Now().UnixMilli(),
		"lifetime":          dialRingLifetime.Milliseconds(),
		"slot_id":           c.own.wireSlot,
		"m.call.intent":     "m.audio",
	}
	if c.own.eventID != "" {
		content["m.relates_to"] = map[string]any{"rel_type": "m.reference", "event_id": c.own.eventID}
	}
	resp, err := a.cli.SendMessageEvent(ctx, c.key.room, typeRTCNotification, content)
	if err != nil {
		return err
	}
	ds.rings = append(ds.rings, resp.EventID)
	callID := ""
	if s := canonicalSlot(c.own.wireSlot); s != roomSlot {
		callID = strings.TrimPrefix(s, "m.call#")
	}
	resp, err = a.cli.SendMessageEvent(ctx, c.key.room, typeCallNotify, map[string]any{
		"application": "m.call", "call_id": callID, "notify_type": "ring", "m.mentions": mentions,
	})
	if err != nil {
		a.log.Warn("cannot send the legacy ring", "err", err)
		return nil
	}
	ds.rings = append(ds.rings, resp.EventID)
	return nil
}

// dialAnswered reports whether the callee joined a ringing outbound call,
// fixing the callee of a room dial to the first allow-listed user in.
func (a *Adapter) dialAnswered(c *call) bool {
	for _, m := range sortedMembers(c) {
		if c.caller == "" && a.allowUsers[m.user] {
			c.caller = m.user
		}
		if m.user == c.caller {
			return true
		}
	}
	return false
}

// declineDial ends a ringing outbound call its callee declined; it
// reports whether ref was one of its rings.
func (a *Adapter) declineDial(c *call, sender id.UserID, ref id.EventID) bool {
	ds := c.dial
	if ds == nil || !c.waiting || sender == a.self() {
		return false
	}
	if c.caller != "" && sender != c.caller || c.caller == "" && !a.allowUsers[sender] {
		return false
	}
	for _, r := range ds.rings {
		if r == ref {
			a.log.Info("the callee declined the call", "session_id", c.sessionID)
			a.endDial(c, soranav1.SessionStateReason_SESSION_STATE_REASON_CALL_DECLINED)
			return true
		}
	}
	return false
}

// endDial ends an outbound call before its Session started: Sorana
// leaves and the Host reports reason.
func (a *Adapter) endDial(c *call, reason soranav1.SessionStateReason) {
	ds := c.dial
	if ds == nil || c.state != attaching {
		return
	}
	c.dial = nil
	if ds.timer != nil {
		ds.timer.Stop()
	}
	a.leave(c)
	sid := c.sessionID
	c.gen++
	c.state, c.waiting, c.sessionID, c.caller = idle, false, "", ""
	// Not offered to the Agent as an incoming call until everyone left.
	c.over = true
	a.o.Host.Abandon(sid, reason)
	a.review(c)
}

// dialPlan picks the transports of an answered outbound call: Sorana
// publishes on the transport its membership names and subscribes on each
// member's, or only on its own when the call uses oldest-membership focus
// selection, where Sorana is the oldest member.
func (a *Adapter) dialPlan(c *call) (p attachPlan, ok bool) {
	p.pub, p.wireSlot, p.focusActive = c.own.focus, c.own.wireSlot, c.own.focusActive
	seen := map[string]bool{}
	for _, m := range sortedMembers(c) {
		if !m.sticky && strings.Contains(string(m.focusActive), "oldest_membership") {
			return attachPlan{sub: []focus{c.own.focus}, pub: c.own.focus, wireSlot: c.own.wireSlot}, true
		}
		f, ok := firstUsable(m.foci)
		if !ok || seen[f.key()] {
			continue
		}
		seen[f.key()] = true
		p.sub = append(p.sub, f)
	}
	return p, len(p.sub) > 0
}

// dialTransports lists the transports Sorana's own media may use on an
// outbound call: the homeserver's (MSC4143), else the LiveKit foci its
// client well-known names (org.matrix.msc4143.rtc_foci), which Matrix
// clients use too.
func dialTransports(ctx context.Context, cli *mautrix.Client, own []focus) []focus {
	if len(own) > 0 {
		return own
	}
	bases := []string{cli.HomeserverURL.String()}
	if _, server, err := cli.UserID.Parse(); err == nil {
		bases = append(bases, "https://"+server)
	}
	for _, base := range bases {
		fs, err := wellKnownFoci(ctx, cli.Client, base)
		if err == nil {
			return fs
		}
	}
	return nil
}

// wellKnownFoci reads the usable rtc_foci of base's client well-known.
func wellKnownFoci(ctx context.Context, client *http.Client, base string) ([]focus, error) {
	u, err := url.JoinPath(base, ".well-known/matrix/client")
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New("no client well-known")
	}
	var wk struct {
		Foci []focus `json:"org.matrix.msc4143.rtc_foci"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&wk); err != nil {
		return nil, err
	}
	var out []focus
	for _, f := range wk.Foci {
		if f.usable() {
			out = append(out, f)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("no usable rtc_foci")
	}
	return out, nil
}
