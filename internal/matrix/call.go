package matrix

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/clock"
	"drkr.io/sorana/internal/telemetry"
	"drkr.io/sorana/internal/transport/livekit"
)

// callKey names one call: a slot in a room.
type callKey struct {
	room id.RoomID
	slot string
}

// callState is where a call stands with the Agent.
type callState int

const (
	// idle: no ring and no Session.
	idle callState = iota
	// ringing: the Agent was offered the call.
	ringing
	// attaching: the Agent accepted; the Session is starting.
	attaching
	// live: the Session runs.
	live
)

// call is one MatrixRTC call the adapter tracks. Only the loop touches it.
type call struct {
	key callKey
	// members are the call's live memberships, by membership key, except
	// Sorana's own.
	members map[string]membership
	// ring is the newest unexpired ring to self.
	ring  *ring
	state callState
	// over: the call was answered, rejected or declined, so it is not
	// offered again until a new ring arrives or every other user left.
	over bool
	// gen invalidates answers and attach results of earlier attempts.
	gen    uint64
	caller id.UserID
	// withdraw ends the Agent's ring.
	withdraw func()
	// dial: an outbound call ringing its callee, in state attaching.
	dial *dialState
	// waiting: accepted, but no member has published a transport yet.
	waiting   bool
	sessionID string
	language  string
	sess      Call
	ending    bool
	ids       *idMap
	own       *ownMembership
	keys      keyState
	// early holds accepted remote keys by membership key until live.
	early map[string][]receivedKey
	// reported marks devices whose dropped key was reported this
	// Session; pending holds reports until the Session starts.
	reported map[string]bool
	pending  map[string]keyRejection
	expiry   clock.Timer
}

// idMap maps LiveKit identities to Matrix users, for the daemon's
// participant roster.
type idMap struct {
	mu sync.Mutex
	m  map[string]string
}

func (x *idMap) user(identity string) string {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.m[identity]
}

func (x *idMap) set(m membership, on bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	for _, ident := range identities(m.user, m.device, m.memberID) {
		if on {
			x.m[ident] = string(m.user)
		} else {
			delete(x.m, ident)
		}
	}
}

func (a *Adapter) callFor(room id.RoomID, slot string) *call {
	k := callKey{room, slot}
	c := a.calls[k]
	if c == nil {
		c = &call{key: k, members: map[string]membership{}, ids: &idMap{m: map[string]string{}}}
		a.calls[k] = c
	}
	return c
}

// roomCalls lists the calls in room.
func (a *Adapter) roomCalls(room id.RoomID) []*call {
	var out []*call
	for k, c := range a.calls {
		if k.room == room {
			out = append(out, c)
		}
	}
	return out
}

func (a *Adapter) self() id.UserID { return a.cli.UserID }

func (a *Adapter) onMembership(m membership) {
	for _, c := range a.roomCalls(m.room) {
		if c.own != nil && c.own.written && c.own.key == m.key {
			if !m.joined && !c.own.leaving {
				if a.stillJoined(c) {
					a.log.Debug("ignoring a superseded leave of our call membership", "room", telemetry.Identifier(m.room))
					return
				}
				a.log.Warn("our call membership was removed", "room", telemetry.Identifier(m.room))
				a.membershipExpired(c)
			}
			return
		}
	}
	if m.joined && m.user == a.self() && m.device == a.cli.DeviceID {
		return // a stale membership of this device from an earlier run
	}
	if !m.joined {
		for _, c := range a.roomCalls(m.room) {
			if old, ok := c.members[m.key]; ok {
				delete(c.members, m.key)
				a.memberLeft(c, old)
				a.review(c)
			}
		}
		return
	}
	c := a.callFor(m.room, m.slot)
	old, had := c.members[m.key]
	c.members[m.key] = m
	if !had || old.device != m.device || old.memberID != m.memberID {
		if had {
			a.memberLeft(c, old)
		}
		a.memberJoined(c, m)
	}
	a.review(c)
}

// stillJoined reports whether the room's current state still holds our
// legacy membership. A sync can deliver an older leave of ours, superseded
// by our join, after that join (Synapse does when the room's event graph
// forks); only the current state says whether we were removed.
func (a *Adapter) stillJoined(c *call) bool {
	o := c.own
	if o.sticky {
		return false
	}
	ctx, cancel := a.request()
	defer cancel()
	var cur legacyMemberContent
	if err := a.cli.StateEvent(ctx, c.key.room, typeCallMember, o.stateKey, &cur); err != nil {
		return false
	}
	return cur.DeviceID == a.cli.DeviceID && cur.CreatedTS == o.created.UnixMilli()
}

func (a *Adapter) onRing(r ring) {
	if !a.allowUsers[r.sender] {
		a.log.Debug("ignoring a ring from a user not allowed", "room", telemetry.Identifier(r.room))
		return
	}
	c := a.callFor(r.room, r.slot)
	if c.ring != nil && c.ring.eventID == r.eventID {
		return
	}
	c.ring = &r
	if c.state == idle {
		c.over = false
	}
	a.review(c)
}

func (a *Adapter) onDecline(room id.RoomID, sender id.UserID, ref id.EventID) {
	for _, c := range a.roomCalls(room) {
		if a.declineDial(c, sender, ref) {
			continue
		}
		if c.ring == nil || c.ring.eventID != ref || (sender != a.self() && sender != c.ring.sender) {
			continue
		}
		c.ring = nil
		if c.state == ringing {
			a.withdrawRing(c)
		}
		c.over = true
		a.review(c)
	}
}

// remoteUsers are the users other than self with a membership.
func (a *Adapter) remoteUsers(c *call) map[id.UserID]bool {
	out := map[id.UserID]bool{}
	for _, m := range c.members {
		if m.user != a.self() {
			out[m.user] = true
		}
	}
	return out
}

// present reports whether u still calls: by an unexpired ring or a
// membership.
func (a *Adapter) present(c *call, u id.UserID) bool {
	if c.ring != nil && c.ring.sender == u {
		return true
	}
	for _, m := range c.members {
		if m.user == u {
			return true
		}
	}
	return false
}

// sortedMembers lists the members, earliest first.
func sortedMembers(c *call) []membership {
	ms := make([]membership, 0, len(c.members))
	for _, m := range c.members {
		ms = append(ms, m)
	}
	slices.SortFunc(ms, func(x, y membership) int {
		if d := x.created.Compare(y.created); d != 0 {
			return d
		}
		return strings.Compare(x.key, y.key)
	})
	return ms
}

// review applies expiry and moves the call on: it offers a new call, ends
// a ring whose caller gave up, and ends a Session nobody else is in.
func (a *Adapter) review(c *call) {
	if a.calls[c.key] != c {
		return
	}
	now := a.clk.Now()
	for k, m := range c.members {
		if !m.expires.After(now) {
			delete(c.members, k)
			a.memberLeft(c, m)
		}
	}
	if c.ring != nil && !c.ring.expires.After(now) {
		c.ring = nil
	}
	remote := a.remoteUsers(c)
	switch c.state {
	case idle:
		if !c.over && (len(remote) > 0 || c.ring != nil) {
			if caller := a.callerOf(c); caller != "" {
				if a.roomAllowed(c.key.room, caller) {
					a.startRing(c, caller)
				} else {
					c.over = true
				}
			}
		}
	case ringing:
		if !a.present(c, c.caller) {
			a.log.Info("caller gave up before the call was answered", "room", telemetry.Identifier(c.key.room))
			a.withdrawRing(c)
		}
	case attaching:
		if c.waiting && c.dial != nil {
			if a.dialAnswered(c) {
				a.startAttach(c)
			}
		} else if c.waiting {
			if !a.present(c, c.caller) {
				a.o.Host.Abandon(c.sessionID, soranav1.SessionStateReason_SESSION_STATE_REASON_CALL_ENDED)
				c.waiting = false
				c.state = idle
			} else {
				a.startAttach(c)
			}
		}
	case live:
		if len(remote) == 0 && !c.ending {
			c.ending = true
			a.log.Info("every other participant left; ending the session", "session_id", c.sessionID)
			c.sess.End(soranav1.SessionStateReason_SESSION_STATE_REASON_CALL_ENDED)
		}
	}
	if c.state == idle && len(remote) == 0 && c.ring == nil {
		c.over = false
		if len(c.members) == 0 {
			if c.expiry != nil {
				c.expiry.Stop()
			}
			delete(a.calls, c.key)
			return
		}
	}
	a.armExpiry(c, now)
}

// armExpiry reviews the call again when its next membership or ring
// expires.
func (a *Adapter) armExpiry(c *call, now time.Time) {
	var next time.Time
	for _, m := range c.members {
		if next.IsZero() || m.expires.Before(next) {
			next = m.expires
		}
	}
	if c.ring != nil && (next.IsZero() || c.ring.expires.Before(next)) {
		next = c.ring.expires
	}
	if c.expiry != nil {
		c.expiry.Stop()
		c.expiry = nil
	}
	if !next.IsZero() {
		c.expiry = a.after(next.Sub(now), func() { a.review(c) })
	}
}

// callerOf picks the allowed user the call is offered for: the ringing
// user, else the earliest allowed member.
func (a *Adapter) callerOf(c *call) id.UserID {
	if c.ring != nil && a.allowUsers[c.ring.sender] {
		return c.ring.sender
	}
	for _, m := range sortedMembers(c) {
		if a.allowUsers[m.user] {
			return m.user
		}
	}
	return ""
}

// roomAllowed reports whether calls from caller are answered in room: an
// allow-listed room, or a direct room of only the caller and self.
func (a *Adapter) roomAllowed(room id.RoomID, caller id.UserID) bool {
	if a.allowRooms[room] {
		return true
	}
	ctx, cancel := a.request()
	defer cancel()
	direct, err := a.isDirect(ctx, room, caller)
	if err != nil {
		a.log.Warn("cannot read the room; not answering", "room", telemetry.Identifier(room), "err", err)
		return false
	}
	if !direct {
		a.log.Info("not answering a call outside a direct room", "room", telemetry.Identifier(room))
	}
	return direct
}

// isDirect reports whether room is a direct room of only user and self:
// its joined members are the two, and it is a plain room, not a space or
// another typed room.
func (a *Adapter) isDirect(ctx context.Context, room id.RoomID, user id.UserID) (bool, error) {
	resp, err := a.cli.JoinedMembers(ctx, room)
	if err != nil {
		return false, err
	}
	_, hasUser := resp.Joined[user]
	_, hasSelf := resp.Joined[a.self()]
	if len(resp.Joined) != 2 || !hasUser || !hasSelf {
		return false, nil
	}
	var create struct {
		Type string `json:"type"`
	}
	if err := a.cli.StateEvent(ctx, room, event.StateCreate, "", &create); err != nil {
		return false, err
	}
	return create.Type == "", nil
}

func (a *Adapter) startRing(c *call, caller id.UserID) {
	c.gen++
	gen := c.gen
	c.state, c.caller = ringing, caller
	a.log.Info("offering a call to the agent", "room", telemetry.Identifier(c.key.room), "caller", telemetry.Identifier(caller))
	c.withdraw = a.o.Host.Ring(Ring{
		Caller:   string(caller),
		Metadata: a.metadata(c),
		Timeout:  a.o.Config.RingTimeout,
	}, func(ans Answer) {
		a.post(func() { a.onAnswer(c, gen, ans) })
	})
}

// metadata is the call's opaque metadata for the Agent.
func (a *Adapter) metadata(c *call) map[string]string {
	md := map[string]string{
		"integration":    "matrix",
		"matrix.room_id": string(c.key.room),
		"matrix.slot_id": c.key.slot,
		"matrix.caller":  string(c.caller),
	}
	if c.dial != nil {
		// The Agent dialled: matrix.caller is the callee.
		md["matrix.direction"] = "outbound"
	}
	return md
}

func (a *Adapter) withdrawRing(c *call) {
	c.gen++
	w := c.withdraw
	c.withdraw = nil
	c.state, c.over = idle, true
	if w != nil {
		w()
	}
}

func (a *Adapter) onAnswer(c *call, gen uint64, ans Answer) {
	if gen != c.gen || c.state != ringing || a.calls[c.key] != c {
		return
	}
	c.withdraw = nil
	c.over = true
	if !ans.Accepted {
		a.log.Info("the agent did not take the call", "room", telemetry.Identifier(c.key.room))
		c.state = idle
		a.review(c)
		return
	}
	c.state, c.sessionID, c.language = attaching, ans.SessionID, ans.Language
	a.startAttach(c)
}

// plan picks the transports: Sorana subscribes on every member's
// published transport (or the oldest member's, when the call uses
// oldest-membership focus selection) and publishes on its homeserver's
// transport if the caller's is of the same kind, else on the caller's.
func (a *Adapter) plan(c *call) (p attachPlan, ok bool) {
	ms := sortedMembers(c)
	var callerM *membership
	oldest := false
	for i := range ms {
		if ms[i].user == c.caller && callerM == nil {
			callerM = &ms[i]
		}
		if !ms[i].sticky && strings.Contains(string(ms[i].focusActive), "oldest_membership") {
			oldest = true
		}
	}
	if callerM == nil {
		return p, false
	}
	callerF, ok := firstUsable(callerM.foci)
	if !ok {
		return p, false
	}
	p.wireSlot, p.focusActive = callerM.wireSlot, callerM.focusActive
	seen := map[string]bool{}
	for _, m := range ms {
		f, ok := firstUsable(m.foci)
		if !ok || seen[f.key()] {
			continue
		}
		seen[f.key()] = true
		p.sub = append(p.sub, f)
		if oldest {
			break
		}
	}
	if oldest {
		p.pub = p.sub[0]
	} else {
		p.pub = callerF
		for _, f := range a.own {
			if (f.URL != "") == (callerF.URL != "") {
				p.pub = f
				break
			}
		}
	}
	return p, true
}

type attachPlan struct {
	sub         []focus
	pub         focus
	wireSlot    string
	focusActive json.RawMessage
}

func firstUsable(fs []focus) (focus, bool) {
	for _, f := range fs {
		if f.usable() {
			return f, true
		}
	}
	return focus{}, false
}

// isOwn reports whether f is one of the homeserver's own transports
// (MSC4143). Foci from the client well-known pass the guard like a
// member's.
func (a *Adapter) isOwn(f focus) bool {
	return slices.ContainsFunc(a.own, func(o focus) bool { return o.key() == f.key() })
}

func (a *Adapter) startAttach(c *call) {
	var (
		p  attachPlan
		ok bool
	)
	if c.dial != nil {
		p, ok = a.dialPlan(c)
	} else {
		p, ok = a.plan(c)
	}
	if !ok {
		c.waiting = true
		return
	}
	c.waiting = false
	c.gen++
	gen := c.gen
	if c.own == nil {
		c.own = a.newOwn(p)
	}
	tm := tokenMember{room: c.key.room, slot: p.wireSlot, memberID: c.own.memberID}
	at := Attach{
		SessionID: c.sessionID, Language: c.language, Caller: string(c.caller), Metadata: a.metadata(c),
		Encrypted: true, User: c.ids.user, Self: string(a.self()),
	}
	a.bg.Add(1)
	go func() {
		defer a.bg.Done()
		sess, err := a.connect(p, tm, at)
		a.post(func() { a.onAttached(c, gen, sess, err) })
	}()
}

// connect fetches the tokens and starts the Session.
func (a *Adapter) connect(p attachPlan, tm tokenMember, at Attach) (Call, error) {
	ctx, cancel := context.WithTimeout(a.ctx, 2*requestTimeout)
	defer cancel()
	grants := map[string]grant{}
	get := func(f focus) (grant, error) {
		if g, ok := grants[f.key()]; ok {
			return g, nil
		}
		g, err := a.fetchGrant(ctx, f, tm, a.isOwn(f))
		if err == nil {
			grants[f.key()] = g
		}
		return g, err
	}
	for _, f := range p.sub {
		g, err := get(f)
		if err != nil {
			a.log.Warn("cannot get a token for a member's transport", "err", err)
			continue
		}
		at.Endpoints = append(at.Endpoints, livekit.Endpoint{URL: g.url, Token: g.jwt, Purpose: livekit.Subscribe})
	}
	g, err := get(p.pub)
	if err == nil && len(at.Endpoints) > 0 {
		at.Endpoints = append(at.Endpoints, livekit.Endpoint{URL: g.url, Token: g.jwt, Purpose: livekit.Publish})
		return a.o.Host.Attach(context.WithoutCancel(ctx), at)
	}
	if err == nil {
		err = errors.New("no member transport is reachable")
	}
	a.o.Host.Abandon(at.SessionID, soranav1.SessionStateReason_SESSION_STATE_REASON_CALL_ENDED)
	return nil, err
}

func (a *Adapter) onAttached(c *call, gen uint64, sess Call, err error) {
	if err != nil {
		a.log.Warn("the call could not start", "room", telemetry.Identifier(c.key.room), "err", err)
		if a.calls[c.key] == c && c.gen == gen {
			if ds := c.dial; ds != nil {
				// The host told the Agent the call ended.
				c.dial = nil
				ds.timer.Stop()
				a.leave(c)
			}
			c.own = nil
			c.state = idle
			a.review(c)
		}
		return
	}
	if a.calls[c.key] != c || c.gen != gen || a.closing {
		sess.End(soranav1.SessionStateReason_SESSION_STATE_REASON_CALL_ENDED)
		return
	}
	if ds := c.dial; ds != nil {
		c.dial = nil
		ds.timer.Stop()
	}
	c.state, c.sess, c.ending = live, sess, false
	c.reported = map[string]bool{}
	a.bg.Add(1)
	go func() {
		defer a.bg.Done()
		<-sess.Done()
		a.post(func() { a.onSessionDone(c, sess) })
	}()
	// A dialled call's membership was written before the ring.
	if !c.own.written {
		if err := a.join(c); err != nil {
			a.log.Warn("cannot write our call membership; ending the session", "room", telemetry.Identifier(c.key.room), "err", err)
			c.ending = true
			sess.End(soranav1.SessionStateReason_SESSION_STATE_REASON_MEMBERSHIP_EXPIRED)
			return
		}
	}
	for key, ks := range c.early {
		if m, ok := c.members[key]; ok {
			for _, k := range ks {
				a.applyKey(c, m, k)
			}
		}
	}
	c.early = nil
	for dev, r := range c.pending {
		a.reportKey(c, dev, r)
	}
	c.pending = nil
	a.rotate(c)
	a.review(c)
}

func (a *Adapter) onSessionDone(c *call, sess Call) {
	if c.sess != sess {
		return
	}
	a.leave(c)
	a.stopKeys(c)
	c.sess, c.state, c.over, c.ending = nil, idle, true, false
	c.reported = nil
	a.review(c)
}

// membershipExpired ends the Session: Sorana is no longer in the call.
func (a *Adapter) membershipExpired(c *call) {
	if c.own != nil {
		c.own.stop()
	}
	if c.dial != nil {
		a.log.Warn("our call membership expired while dialling; ending the call", "session_id", c.sessionID)
		a.endDial(c, soranav1.SessionStateReason_SESSION_STATE_REASON_MEMBERSHIP_EXPIRED)
		return
	}
	if c.state == live && !c.ending {
		c.ending = true
		a.log.Warn("our call membership expired; ending the session", "session_id", c.sessionID)
		c.sess.End(soranav1.SessionStateReason_SESSION_STATE_REASON_MEMBERSHIP_EXPIRED)
	}
}

func (a *Adapter) memberJoined(c *call, m membership) {
	c.ids.set(m, true)
	if c.state == live {
		a.shareOrRotate(c, m)
	}
	a.retryHeld(m)
}

func (a *Adapter) memberLeft(c *call, m membership) {
	c.ids.set(m, false)
	delete(c.early, m.key)
	if c.state == live {
		for _, ident := range identities(m.user, m.device, m.memberID) {
			c.sess.ForgetParticipant(ident)
		}
		a.rotate(c)
	}
}

// shutdown withdraws rings and ends every Session as Run returns.
func (a *Adapter) shutdown() {
	a.closing = true
	for _, c := range a.calls {
		switch c.state {
		case ringing:
			a.withdrawRing(c)
		case attaching:
			a.endDial(c, soranav1.SessionStateReason_SESSION_STATE_REASON_CALL_ENDED)
		case live:
			a.leave(c)
			if !c.ending {
				c.ending = true
				c.sess.End(soranav1.SessionStateReason_SESSION_STATE_REASON_CALL_ENDED)
			}
		}
		if c.expiry != nil {
			c.expiry.Stop()
		}
	}
}
