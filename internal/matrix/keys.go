package matrix

import (
	"crypto/rand"
	"time"

	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/clock"
	"drkr.io/sorana/internal/telemetry"
)

// keySize is the length of Sorana's own media keys.
const keySize = 16

// maxHeld bounds the keys held per room for devices with no membership
// yet; heldFor is how long one is held.
const (
	maxHeld = 32
	heldFor = time.Minute
)

// keyState is Sorana's own media key in a call.
type keyState struct {
	have    bool
	index   uint32
	secret  []byte
	created time.Time
	tok     uint64
	timer   clock.Timer
}

// keyRejection is a dropped key waiting to be reported.
type keyRejection struct {
	user   id.UserID
	device id.DeviceID
	reason soranav1.MediaKeyRejectedReason
}

// heldKey is a key from a device whose membership has not arrived.
type heldKey struct {
	sender id.UserID
	dev    *id.Device
	typ    event.Type
	key    receivedKey
	at     time.Time
}

// rotate makes a new own key, sends it to every member device and uses
// it keyDelay later.
func (a *Adapter) rotate(c *call) {
	k := &c.keys
	idx := uint32(0)
	if k.have {
		idx = (k.index + 1) % 256
	}
	secret := make([]byte, keySize)
	_, _ = rand.Read(secret)
	if err := c.sess.InstallLocalKey(idx, secret); err != nil {
		a.log.Error("cannot install our media key", "err", err)
		return
	}
	k.have, k.index, k.secret = true, idx, secret
	a.sendKey(c, sortedMembers(c))
	k.created = a.clk.Now()
	k.tok++
	tok := k.tok
	if k.timer != nil {
		k.timer.Stop()
	}
	k.timer = a.after(keyDelay, func() {
		if c.keys.tok != tok || c.sess == nil {
			return
		}
		if err := c.sess.ActivateLocalKey(idx); err != nil {
			a.log.Error("cannot use our media key", "err", err)
		}
	})
}

// shareOrRotate gives a joiner our key: the current one if it is younger
// than keyShareWindow, else a new one for everybody.
func (a *Adapter) shareOrRotate(c *call, m membership) {
	if c.keys.have && a.clk.Now().Sub(c.keys.created) < keyShareWindow {
		a.sendKey(c, []membership{m})
		return
	}
	a.rotate(c)
}

func (a *Adapter) stopKeys(c *call) {
	c.keys.tok++
	if c.keys.timer != nil {
		c.keys.timer.Stop()
	}
	c.keys = keyState{}
}

// trusted reports whether dev is cross-signed by its owner (MSC4153).
func (a *Adapter) trusted(dev *id.Device) bool {
	ctx, cancel := a.request()
	defer cancel()
	ts, err := a.mach.ResolveTrustContext(ctx, dev)
	return err == nil && ts >= id.TrustStateCrossSignedTOFU
}

// sendKey sends our current key to each member device that is
// cross-signed, Olm-encrypted, in the member's event format.
func (a *Adapter) sendKey(c *call, to []membership) {
	if c.own == nil {
		return
	}
	for _, m := range to {
		ctx, cancel := a.request()
		dev, err := a.mach.GetOrFetchDevice(ctx, m.user, m.device)
		cancel()
		if err != nil {
			a.log.Warn("cannot look up a member device; not sending it our media key", "device", m.device, "err", err)
			continue
		}
		if !a.trusted(dev) {
			a.log.Warn("not sending our media key to a device that is not cross-signed",
				"user", telemetry.Identifier(m.user), "device", m.device)
			continue
		}
		t := typeKeysLegacy
		if m.sticky {
			t = typeKeys
		}
		content := keyEventContent(m.sticky, c.key.room, c.own.memberID, a.cli.DeviceID, c.keys.index, c.keys.secret)
		ctx, cancel = a.request()
		err = a.mach.SendEncryptedToDevice(ctx, dev, t, event.Content{Raw: content})
		cancel()
		if err != nil {
			a.log.Warn("cannot send our media key", "device", m.device, "err", err)
		}
	}
}

// onKey takes a received media key. It is accepted only if it came
// Olm-encrypted from the device of the sender's membership and that
// device is cross-signed.
func (a *Adapter) onKey(sender id.UserID, dev *id.Device, t event.Type, k receivedKey, encrypted bool) {
	var (
		match   *membership
		in      *call
		hasUser bool
	)
	for _, c := range a.roomCalls(k.room) {
		for _, m := range c.members {
			if m.user != sender {
				continue
			}
			hasUser = true
			if dev != nil && m.device == dev.DeviceID && (match == nil || m.memberID == k.memberID) {
				match, in = &m, c
			}
		}
	}
	device := k.claimed
	if dev != nil {
		device = dev.DeviceID
	}
	var reason soranav1.MediaKeyRejectedReason
	switch {
	case !encrypted:
		reason = soranav1.MediaKeyRejectedReason_MEDIA_KEY_REJECTED_REASON_NOT_ENCRYPTED
	case dev == nil:
		reason = soranav1.MediaKeyRejectedReason_MEDIA_KEY_REJECTED_REASON_UNTRUSTED
	case k.claimed != "" && k.claimed != dev.DeviceID:
		reason = soranav1.MediaKeyRejectedReason_MEDIA_KEY_REJECTED_REASON_DEVICE_MISMATCH
	case match == nil && hasUser:
		reason = soranav1.MediaKeyRejectedReason_MEDIA_KEY_REJECTED_REASON_DEVICE_MISMATCH
	case match == nil:
		a.hold(heldKey{sender: sender, dev: dev, typ: t, key: k, at: a.clk.Now()})
		return
	case !a.trusted(dev):
		reason = soranav1.MediaKeyRejectedReason_MEDIA_KEY_REJECTED_REASON_UNTRUSTED
	}
	if reason != soranav1.MediaKeyRejectedReason_MEDIA_KEY_REJECTED_REASON_UNSPECIFIED {
		a.rejectKey(k.room, keyRejection{user: sender, device: device, reason: reason})
		return
	}
	if in.state == live {
		a.applyKey(in, *match, k)
		return
	}
	if in.early == nil {
		in.early = map[string][]receivedKey{}
	}
	ks := append(in.early[match.key], k)
	if len(ks) > 4 {
		ks = ks[len(ks)-4:]
	}
	in.early[match.key] = ks
}

// applyKey installs a member's key under each identity it may hold.
func (a *Adapter) applyKey(c *call, m membership, k receivedKey) {
	for _, ident := range identities(m.user, m.device, m.memberID) {
		if err := c.sess.SetRemoteKey(ident, k.index, k.secret); err != nil {
			a.log.Warn("cannot install a member's media key", "device", m.device, "err", err)
			return
		}
	}
}

// hold keeps a key until its device's membership arrives.
func (a *Adapter) hold(h heldKey) {
	hs := a.held[h.key.room]
	if len(hs) >= maxHeld {
		hs = hs[1:]
	}
	a.held[h.key.room] = append(hs, h)
}

// retryHeld takes the held keys of m's device again.
func (a *Adapter) retryHeld(m membership) {
	hs := a.held[m.room]
	if len(hs) == 0 {
		return
	}
	now := a.clk.Now()
	var keep, retry []heldKey
	for _, h := range hs {
		switch {
		case now.Sub(h.at) > heldFor:
		case h.sender == m.user && h.dev != nil && h.dev.DeviceID == m.device:
			retry = append(retry, h)
		default:
			keep = append(keep, h)
		}
	}
	if len(keep) == 0 {
		delete(a.held, m.room)
	} else {
		a.held[m.room] = keep
	}
	for _, h := range retry {
		a.onKey(h.sender, h.dev, h.typ, h.key, true)
	}
}

// rejectKey reports a dropped key once per device per Session, in every
// call of the room; before a Session starts, the report waits for it.
func (a *Adapter) rejectKey(room id.RoomID, r keyRejection) {
	calls := a.roomCalls(room)
	if len(calls) == 0 {
		a.log.Warn("dropped a media key for a room with no call",
			"user", telemetry.Identifier(r.user), "device", r.device, "reason", r.reason)
		return
	}
	dev := string(r.user) + "|" + string(r.device)
	for _, c := range calls {
		if c.state == live {
			a.reportKey(c, dev, r)
			continue
		}
		if c.pending == nil {
			c.pending = map[string]keyRejection{}
		}
		c.pending[dev] = r
	}
}

func (a *Adapter) reportKey(c *call, dev string, r keyRejection) {
	if c.reported[dev] {
		return
	}
	c.reported[dev] = true
	a.log.Warn("dropped a media key; that device stays silent until it is cross-signed and matches its membership",
		"session_id", c.sessionID, "user", telemetry.Identifier(r.user), "device", r.device, "reason", r.reason)
	c.sess.KeyRejected(string(r.user), string(r.device), r.reason)
}
