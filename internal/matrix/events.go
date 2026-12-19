package matrix

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// MatrixRTC event types. Each membership, ring and decline is read in
// every name it is sent under; Sorana writes the sticky membership only
// where the homeserver supports sticky events (MSC4354), and the legacy
// state event otherwise.
var (
	// Legacy membership: one state event per device (MSC3401 naming).
	typeCallMember = event.Type{Type: "org.matrix.msc3401.call.member", Class: event.StateEventType}
	// Sticky membership (MSC4143 with MSC4354), unstable and stable names.
	typeRTCMemberUnstable = event.Type{Type: "org.matrix.msc4143.rtc.member", Class: event.MessageEventType}
	typeRTCMember         = event.Type{Type: "m.rtc.member", Class: event.MessageEventType}
	// Ring (MSC4075) and its legacy name.
	typeRTCNotification = event.Type{Type: "org.matrix.msc4075.rtc.notification", Class: event.MessageEventType}
	typeCallNotify      = event.Type{Type: "org.matrix.msc4075.call.notify", Class: event.MessageEventType}
	// Decline of a ring (MSC4310).
	typeRTCDecline = event.Type{Type: "org.matrix.msc4310.rtc.decline", Class: event.MessageEventType}
	// Media keys, sent Olm-encrypted to each member device: the legacy
	// event to state-event members, the stable one to sticky members.
	typeKeysLegacy = event.Type{Type: "io.element.call.encryption_keys", Class: event.ToDeviceEventType}
	typeKeys       = event.Type{Type: "m.rtc.encryption_key", Class: event.ToDeviceEventType}
)

const (
	// roomSlot is the slot of the room-wide m.call application. Its
	// unstable spelling "m.call#ROOM" names the same slot.
	roomSlot = "m.call#room"
	// legacyExpiry is a legacy membership's lifetime when it gives none.
	legacyExpiry = 4 * time.Hour
	// stickyLifetime is a sticky event's longest life (MSC4354).
	stickyLifetime = time.Hour
	// maxRingLifetime caps a ring's lifetime (MSC4075).
	maxRingLifetime = 2 * time.Minute
	// maxSenderAhead is how far a ring's sender_ts may be ahead of its
	// origin_server_ts before the lifetime counts from the latter.
	maxSenderAhead = 20 * time.Second
	// legacyRingLifetime is how long a legacy call.notify ring lasts; the
	// legacy event carries no lifetime.
	legacyRingLifetime = time.Minute
)

// callEventType reports whether t is a membership, ring or decline type.
func callEventType(t string) bool {
	switch t {
	case typeCallMember.Type, typeRTCMemberUnstable.Type, typeRTCMember.Type,
		typeRTCNotification.Type, typeCallNotify.Type, typeRTCDecline.Type:
		return true
	}
	return false
}

// canonicalSlot maps both spellings of the room-wide m.call slot to one.
func canonicalSlot(s string) string {
	if s == "m.call#ROOM" {
		return roomSlot
	}
	return s
}

// focus is one MatrixRTC transport: a LiveKit SFU reached either by a URL
// whose tokens the member's homeserver issues (MSC4195), or through a
// LiveKit JWT service.
type focus struct {
	Type string `json:"type"`
	// URL is the SFU of an MSC4195 transport.
	URL string `json:"url,omitempty"`
	// ServiceURL is the JWT service of a legacy transport.
	ServiceURL string `json:"livekit_service_url,omitempty"`
	// Alias is the legacy transport's LiveKit room alias.
	Alias string `json:"livekit_alias,omitempty"`
}

// usable reports whether Sorana can take part through f.
func (f focus) usable() bool {
	switch f.Type {
	case "livekit", "m.livekit":
		return f.URL != "" || f.ServiceURL != ""
	}
	return false
}

// key identifies f's SFU and token path, for deduplication.
func (f focus) key() string { return f.Type + "|" + f.URL + "|" + f.ServiceURL }

// membership is one device's call membership in either format.
type membership struct {
	room id.RoomID
	// slot is the canonical slot ID; wireSlot as the member wrote it.
	slot, wireSlot string
	user           id.UserID
	device         id.DeviceID
	// memberID is the membership's MatrixRTC member ID.
	memberID string
	// sticky: the MSC4143 sticky event format; otherwise the legacy
	// state event.
	sticky bool
	// key names the membership's slot in the room: the state key, or the
	// sender and sticky key. A later event with the same key replaces it.
	key string
	// joined is false for a leave.
	joined bool
	// foci are the member's published transports, preferred first.
	foci []focus
	// focusActive is the legacy focus_active object, copied into ours.
	focusActive json.RawMessage
	// created is when the member joined; expires when the membership
	// lapses unless renewed.
	created, expires time.Time
}

// legacyMemberContent is the legacy state event's content.
type legacyMemberContent struct {
	Application  string          `json:"application"`
	CallID       *string         `json:"call_id"`
	Scope        string          `json:"scope,omitempty"`
	DeviceID     id.DeviceID     `json:"device_id"`
	MembershipID string          `json:"membershipID,omitempty"`
	Expires      int64           `json:"expires,omitempty"`
	CreatedTS    int64           `json:"created_ts,omitempty"`
	FocusActive  json.RawMessage `json:"focus_active,omitempty"`
	FociPref     []focus         `json:"foci_preferred"`
	Intent       string          `json:"m.call.intent,omitempty"`
}

// parseLegacyMember reads a legacy call membership state event. An empty
// content is the device's leave.
func parseLegacyMember(evt *event.Event) (membership, error) {
	sk := evt.GetStateKey()
	m := membership{room: evt.RoomID, user: evt.Sender, key: "state|" + sk}
	if !strings.HasPrefix(sk, "_"+string(evt.Sender)+"_") && !strings.HasPrefix(sk, string(evt.Sender)+"_") {
		return m, errors.New("state key does not belong to the sender")
	}
	var c legacyMemberContent
	if len(evt.Content.VeryRaw) > 0 {
		if err := json.Unmarshal(evt.Content.VeryRaw, &c); err != nil {
			return m, err
		}
	}
	if c.Application == "" && c.DeviceID == "" {
		return m, nil // left
	}
	if c.Application != "m.call" || c.CallID == nil || c.DeviceID == "" {
		return m, errors.New("not an m.call membership")
	}
	m.slot, m.wireSlot = roomSlot, "m.call#ROOM"
	if *c.CallID != "" {
		m.slot = "m.call#" + *c.CallID
		m.wireSlot = m.slot
	}
	m.device = c.DeviceID
	m.memberID = c.MembershipID
	if m.memberID == "" {
		m.memberID = string(evt.Sender) + ":" + string(c.DeviceID)
	}
	m.joined = true
	m.foci = c.FociPref
	m.focusActive = c.FocusActive
	m.created = time.UnixMilli(evt.Timestamp)
	if c.CreatedTS > 0 {
		m.created = time.UnixMilli(c.CreatedTS)
	}
	exp := legacyExpiry
	if c.Expires > 0 {
		exp = time.Duration(c.Expires) * time.Millisecond
	}
	m.expires = m.created.Add(exp)
	return m, nil
}

// stickyMemberContent is the MSC4143 sticky membership's content.
type stickyMemberContent struct {
	SlotID      string `json:"slot_id"`
	Application struct {
		Type string `json:"type"`
	} `json:"application"`
	Member struct {
		UserID     id.UserID   `json:"user_id,omitempty"`
		DeviceID   id.DeviceID `json:"device_id,omitempty"`
		ID         string      `json:"id"`
		Membership string      `json:"membership"`
	} `json:"member"`
	Transports struct {
		Published    []focus  `json:"published"`
		CanSubscribe []string `json:"can_subscribe"`
	} `json:"transports"`
	StickyKeyUnstable string `json:"msc4354_sticky_key,omitempty"`
	StickyKey         string `json:"sticky_key,omitempty"`
}

// parseStickyMember reads a sticky membership event.
func parseStickyMember(evt *event.Event) (membership, error) {
	var c stickyMemberContent
	if err := json.Unmarshal(evt.Content.VeryRaw, &c); err != nil {
		return membership{}, err
	}
	sk := c.StickyKeyUnstable
	if sk == "" {
		sk = c.StickyKey
	}
	if c.StickyKey != "" && c.StickyKeyUnstable != "" && c.StickyKey != c.StickyKeyUnstable {
		return membership{}, errors.New("sticky keys differ")
	}
	if sk == "" || c.SlotID == "" || c.Member.ID == "" {
		return membership{}, errors.New("missing slot_id, member.id or sticky key")
	}
	m := membership{
		room: evt.RoomID, slot: canonicalSlot(c.SlotID), wireSlot: c.SlotID, user: evt.Sender, memberID: c.Member.ID,
		sticky: true, key: "sticky|" + string(evt.Sender) + "|" + sk,
	}
	switch c.Member.Membership {
	case "leave":
		return m, nil
	case "join":
	default:
		return m, errors.New("member.membership is neither join nor leave")
	}
	if c.Member.UserID != evt.Sender {
		return m, errors.New("member.user_id is not the sender")
	}
	if c.Member.DeviceID == "" || c.Application.Type == "" || !strings.HasPrefix(c.SlotID, c.Application.Type+"#") {
		return m, errors.New("missing member.device_id or a slot_id outside the application")
	}
	m.device = c.Member.DeviceID
	m.joined = true
	m.foci = c.Transports.Published
	m.created = time.UnixMilli(evt.Timestamp)
	m.expires = evt.GetStickyUntil()
	if m.expires.IsZero() {
		m.expires = m.created.Add(stickyLifetime)
	}
	return m, nil
}

// ring is an incoming call notification.
type ring struct {
	room    id.RoomID
	slot    string
	sender  id.UserID
	eventID id.EventID
	expires time.Time
}

type mentions struct {
	UserIDs []id.UserID `json:"user_ids,omitempty"`
	Room    bool        `json:"room,omitempty"`
}

func (m *mentions) targets(u id.UserID) bool {
	if m == nil {
		return false
	}
	if m.Room {
		return true
	}
	for _, x := range m.UserIDs {
		if x == u {
			return true
		}
	}
	return false
}

// parseRing reads a ring in either name addressed to self, received at
// now. It returns false for events that are not rings for self.
func parseRing(evt *event.Event, self id.UserID, now time.Time) (ring, bool) {
	r := ring{room: evt.RoomID, sender: evt.Sender, eventID: evt.ID}
	if evt.Sender == self {
		return r, false
	}
	switch evt.Type.Type {
	case typeRTCNotification.Type:
		var c struct {
			SlotID    string    `json:"slot_id"`
			Mentions  *mentions `json:"m.mentions"`
			SenderTS  *int64    `json:"sender_ts"`
			Lifetime  *int64    `json:"lifetime"`
			StickyKey string    `json:"msc4354_sticky_key"`
		}
		if json.Unmarshal(evt.Content.VeryRaw, &c) != nil || c.SenderTS == nil || c.Lifetime == nil ||
			*c.SenderTS < 0 || *c.Lifetime < 0 || !c.Mentions.targets(self) {
			return r, false
		}
		r.slot = canonicalSlot(c.SlotID)
		if r.slot == "" {
			r.slot = roomSlot
		}
		basis := time.UnixMilli(*c.SenderTS)
		if origin := time.UnixMilli(evt.Timestamp); basis.Sub(origin) > maxSenderAhead {
			basis = origin
		}
		r.expires = basis.Add(min(time.Duration(*c.Lifetime)*time.Millisecond, maxRingLifetime))
		if limit := now.Add(maxRingLifetime); r.expires.After(limit) {
			r.expires = limit
		}
	case typeCallNotify.Type:
		var c struct {
			Application string    `json:"application"`
			Mentions    *mentions `json:"m.mentions"`
			NotifyType  string    `json:"notify_type"`
			CallID      string    `json:"call_id"`
		}
		if json.Unmarshal(evt.Content.VeryRaw, &c) != nil || c.NotifyType != "ring" ||
			c.Application != "m.call" || !c.Mentions.targets(self) {
			return r, false
		}
		r.slot = roomSlot
		if c.CallID != "" {
			r.slot = "m.call#" + c.CallID
		}
		r.expires = time.UnixMilli(evt.Timestamp).Add(legacyRingLifetime)
	default:
		return r, false
	}
	return r, r.expires.After(now)
}

// parseDecline returns the ring event a decline refers to.
func parseDecline(evt *event.Event) (id.EventID, bool) {
	var c struct {
		RelatesTo struct {
			RelType string     `json:"rel_type"`
			EventID id.EventID `json:"event_id"`
		} `json:"m.relates_to"`
		StickyKey string `json:"msc4354_sticky_key"`
	}
	if json.Unmarshal(evt.Content.VeryRaw, &c) != nil {
		return "", false
	}
	if c.RelatesTo.EventID != "" {
		return c.RelatesTo.EventID, true
	}
	if c.StickyKey != "" {
		return id.EventID(c.StickyKey), true
	}
	return "", false
}

// mediaKey is a media key on the wire.
type mediaKey struct {
	Index *int   `json:"index"`
	Key   string `json:"key"`
}

// keyContent is either media key to-device event's content.
type keyContent struct {
	RoomID   id.RoomID `json:"room_id"`
	MemberID string    `json:"member_id,omitempty"`
	MediaKey *mediaKey `json:"media_key,omitempty"`
	// Keys is the legacy event's older name for media_key.
	Keys   *mediaKey `json:"keys,omitempty"`
	Member struct {
		ClaimedDeviceID id.DeviceID `json:"claimed_device_id,omitempty"`
		ID              string      `json:"id,omitempty"`
	} `json:"member"`
}

// receivedKey is a parsed media key event.
type receivedKey struct {
	room     id.RoomID
	memberID string
	claimed  id.DeviceID
	index    uint32
	secret   []byte
}

// parseKey reads a media key event's content of type t.
func parseKey(t event.Type, raw json.RawMessage) (receivedKey, error) {
	var c keyContent
	if err := json.Unmarshal(raw, &c); err != nil {
		return receivedKey{}, err
	}
	mk := c.MediaKey
	memberID := c.MemberID
	if t == typeKeysLegacy {
		if mk == nil {
			mk = c.Keys
		}
		if memberID == "" {
			memberID = c.Member.ID
		}
	}
	if mk == nil || mk.Index == nil || *mk.Index < 0 || *mk.Index > 255 || c.RoomID == "" {
		return receivedKey{}, errors.New("missing room_id or a valid media_key")
	}
	secret, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(mk.Key, "="))
	if err != nil || len(secret) == 0 {
		return receivedKey{}, errors.New("media_key.key is not base64")
	}
	return receivedKey{
		room: c.RoomID, memberID: memberID, claimed: c.Member.ClaimedDeviceID,
		index: uint32(*mk.Index), secret: secret,
	}, nil
}

// keyEventContent is our media key for a member of the given format.
func keyEventContent(sticky bool, room id.RoomID, memberID string, device id.DeviceID, index uint32, secret []byte) map[string]any {
	mk := map[string]any{"index": index, "key": base64.RawStdEncoding.EncodeToString(secret)}
	c := map[string]any{
		"room_id":   room,
		"member_id": memberID,
		"media_key": mk,
		"member":    map[string]any{"claimed_device_id": device},
	}
	if !sticky {
		c["keys"] = mk
		c["member"] = map[string]any{"claimed_device_id": device, "id": memberID}
	}
	return c
}
