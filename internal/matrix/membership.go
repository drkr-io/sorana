package matrix

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	"drkr.io/sorana/internal/clock"
	"drkr.io/sorana/internal/telemetry"
)

// ownMembership is Sorana's membership in a call. It is the sticky event
// where the homeserver supports sticky events, else the legacy state
// event. With delayed events (MSC4140) a leave is scheduled leaveDelay
// ahead and restarted every restartEvery, so the homeserver ends the
// membership if Sorana disappears; without them the membership expires
// after ownExpiry unless renewed.
type ownMembership struct {
	sticky   bool
	memberID string
	stateKey string
	// key is the membership key our events parse to.
	key         string
	wireSlot    string
	focus       focus
	focusActive json.RawMessage
	created     time.Time
	delayID     id.DelayID
	// eventID is our join event, which our ring refers to.
	eventID id.EventID
	// deadline is when the membership lapses unless refreshed.
	deadline time.Time
	timer    clock.Timer
	tok      uint64
	written  bool
	leaving  bool
}

// stop cancels the refresh.
func (o *ownMembership) stop() {
	o.tok++
	if o.timer != nil {
		o.timer.Stop()
		o.timer = nil
	}
}

func (a *Adapter) newOwn(p attachPlan) *ownMembership {
	o := &ownMembership{sticky: a.sticky, wireSlot: p.wireSlot, focus: p.pub, focusActive: p.focusActive}
	if o.wireSlot == "" {
		o.wireSlot = "m.call#ROOM"
	}
	self, dev := string(a.self()), string(a.cli.DeviceID)
	if o.sticky {
		o.memberID = rand.Text()
		o.key = "sticky|" + self + "|" + o.memberID
	} else {
		o.memberID = self + ":" + dev
		o.stateKey = "_" + self + "_" + dev + "_m.call"
		o.key = "state|" + o.stateKey
	}
	return o
}

// joinContent is our joined membership at now.
func (a *Adapter) joinContent(o *ownMembership, now time.Time) any {
	if o.sticky {
		return map[string]any{
			"slot_id":     o.wireSlot,
			"application": map[string]any{"type": "m.call", "m.call.intent": "m.audio"},
			"member": map[string]any{
				"user_id": a.self(), "device_id": a.cli.DeviceID, "id": o.memberID, "membership": "join",
			},
			"transports": map[string]any{
				"published":     []focus{o.focus},
				"can_subscribe": []string{"livekit", "m.livekit"},
			},
			"msc4354_sticky_key": o.memberID,
		}
	}
	callID := ""
	if s := canonicalSlot(o.wireSlot); s != roomSlot {
		callID = strings.TrimPrefix(s, "m.call#")
	}
	active := o.focusActive
	if len(active) == 0 {
		active = json.RawMessage(`{"type":"livekit","focus_selection":"oldest_membership"}`)
	}
	expires := legacyExpiry
	if o.delayID == "" {
		expires = now.Sub(o.created) + ownExpiry
	}
	return map[string]any{
		"application":    "m.call",
		"call_id":        callID,
		"scope":          "m.room",
		"device_id":      a.cli.DeviceID,
		"membershipID":   o.memberID,
		"created_ts":     o.created.UnixMilli(),
		"expires":        expires.Milliseconds(),
		"focus_active":   active,
		"foci_preferred": []focus{o.focus},
		"m.call.intent":  "m.audio",
	}
}

// leaveContent is our left membership.
func leaveContent(o *ownMembership) any {
	if o.sticky {
		return map[string]any{
			"slot_id":            o.wireSlot,
			"member":             map[string]any{"id": o.memberID, "membership": "leave"},
			"msc4354_sticky_key": o.memberID,
		}
	}
	return map[string]any{}
}

// send writes content as our membership event, delayed by delay if set.
func (a *Adapter) send(ctx context.Context, room id.RoomID, o *ownMembership, content any, delay time.Duration) (*mautrix.RespSendEvent, error) {
	if o.sticky {
		return a.cli.SendMessageEvent(ctx, room, typeRTCMemberUnstable, content,
			mautrix.ReqSendEvent{UnstableDelay: delay, UnstableStickyDuration: stickyLifetime})
	}
	return a.cli.SendStateEvent(ctx, room, typeCallMember, o.stateKey, content, mautrix.ReqSendEvent{UnstableDelay: delay})
}

// join writes our membership, scheduling the delayed leave first.
func (a *Adapter) join(c *call) error {
	o := c.own
	ctx, cancel := a.request()
	defer cancel()
	now := a.clk.Now()
	o.created = now
	if a.delayed {
		resp, err := a.send(ctx, c.key.room, o, leaveContent(o), leaveDelay)
		switch {
		case err != nil:
			a.log.Warn("cannot schedule our delayed leave; renewing the membership instead", "err", err)
		case resp.UnstableDelayID == "":
			a.log.Warn("the homeserver returned no delay_id; renewing the membership instead")
		default:
			o.delayID = resp.UnstableDelayID
			a.delegate(ctx, c, o)
		}
	}
	resp, err := a.send(ctx, c.key.room, o, a.joinContent(o, now), 0)
	if err != nil {
		if o.delayID != "" {
			_, _ = a.cli.UpdateDelayedEvent(ctx, &mautrix.ReqUpdateDelayedEvent{DelayID: o.delayID, Action: event.DelayActionCancel})
		}
		return err
	}
	o.eventID = resp.EventID
	o.written = true
	if o.delayID != "" {
		o.deadline = now.Add(leaveDelay)
	} else {
		o.deadline = now.Add(ownExpiry)
	}
	a.scheduleRefresh(c, o)
	a.log.Info("joined the call", "room", telemetry.Identifier(c.key.room), "sticky", o.sticky, "delayed_leave", o.delayID != "")
	return nil
}

// delegate hands the delayed leave to the homeserver when Sorana
// publishes on the homeserver's own SFU (MSC4195), so it fires when
// Sorana's media leaves even if Sorana cannot. Sorana keeps restarting
// it too.
func (a *Adapter) delegate(ctx context.Context, c *call, o *ownMembership) {
	if o.focus.URL == "" || !a.isOwn(o.focus) {
		return
	}
	err := hsPost(ctx, a.cli, delegatePaths, map[string]any{
		"url": o.focus.URL, "room_id": c.key.room, "slot_id": o.wireSlot,
		"member_id": o.memberID, "delay_id": o.delayID,
	}, nil)
	if err != nil {
		a.log.Debug("delayed leave not delegated to the SFU", "err", err)
	}
}

func (a *Adapter) scheduleRefresh(c *call, o *ownMembership) {
	every := restartEvery
	if o.delayID == "" {
		every = renewEvery
	}
	o.tok++
	tok := o.tok
	o.timer = a.after(every, func() { a.refresh(c, o, tok) })
}

// refresh restarts the delayed leave or renews the membership. If our
// membership has lapsed, the Session ends.
func (a *Adapter) refresh(c *call, o *ownMembership, tok uint64) {
	if c.own != o || o.tok != tok || o.leaving {
		return
	}
	ctx, cancel := a.request()
	defer cancel()
	now := a.clk.Now()
	var err error
	if o.delayID != "" {
		_, err = a.cli.UpdateDelayedEvent(ctx, &mautrix.ReqUpdateDelayedEvent{DelayID: o.delayID, Action: event.DelayActionRestart})
		switch {
		case err == nil:
			o.deadline = now.Add(leaveDelay)
		case errors.Is(err, mautrix.MNotFound):
			o.deadline = now // the leave was sent already
		}
	} else {
		_, err = a.send(ctx, c.key.room, o, a.joinContent(o, now), 0)
		if err == nil {
			o.deadline = now.Add(ownExpiry)
		}
	}
	if err != nil {
		a.log.Warn("cannot refresh our call membership", "err", err)
		if !now.Before(o.deadline) {
			a.membershipExpired(c)
			return
		}
	}
	a.scheduleRefresh(c, o)
}

// leave ends our membership: the delayed leave is sent at once, or the
// leave written directly.
func (a *Adapter) leave(c *call) {
	o := c.own
	c.own = nil
	if o == nil || !o.written {
		return
	}
	o.leaving = true
	o.stop()
	ctx, cancel := a.request()
	defer cancel()
	if o.delayID != "" {
		_, err := a.cli.UpdateDelayedEvent(ctx, &mautrix.ReqUpdateDelayedEvent{DelayID: o.delayID, Action: event.DelayActionSend})
		if err == nil {
			return
		}
	}
	if _, err := a.send(ctx, c.key.room, o, leaveContent(o), 0); err != nil {
		a.log.Warn("cannot leave the call", "room", telemetry.Identifier(c.key.room), "err", err)
	}
}
