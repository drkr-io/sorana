package matrix_test

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"maunium.net/go/mautrix/id"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/matrix"
	"drkr.io/sorana/internal/matrix/matrixtest"
	"drkr.io/sorana/internal/transport/livekit"
)

// newDialFixture is a fixture whose homeserver names its JWT service in
// its client well-known, as Element Call deployments do.
func newDialFixture(t *testing.T, o fixtureOptions) *fixture {
	t.Helper()
	return newFixtureWith(t, o, func(f *fixture) {
		f.hs.SetWellKnownFoci(map[string]any{"type": "livekit", "livekit_service_url": f.jwt.URL})
	})
}

// writes lists the assistant's events of type typ.
func (f *fixture) writes(typ string) []matrixtest.Write {
	var out []matrixtest.Write
	for _, w := range f.hs.Writes(matrixtest.UserID) {
		if w.Type == typ {
			out = append(out, w)
		}
	}
	return out
}

func content(t *testing.T, w matrixtest.Write) map[string]any {
	t.Helper()
	var c map[string]any
	if err := json.Unmarshal(w.Content, &c); err != nil {
		t.Fatal(err)
	}
	return c
}

func (f *fixture) dial(sid string, d matrix.Dial) matrix.DialResult {
	f.t.Helper()
	d.SessionID = sid
	return f.a.Dial(d)
}

func ringing(t *testing.T, r matrix.DialResult) {
	t.Helper()
	if r.Outcome != soranav1.CallDialOutcome_CALL_DIAL_OUTCOME_RINGING {
		t.Fatalf("dial = %+v, want ringing", r)
	}
}

// waitAbandoned waits until Session sid ended before it started and
// returns why.
func (f *fixture) waitAbandoned(sid string) soranav1.SessionStateReason {
	f.t.Helper()
	var r soranav1.SessionStateReason
	waitFor(f.t, "the dialled call's end", func() bool {
		var ok bool
		r, ok = f.host.abandonReason(sid)
		return ok
	})
	return r
}

// Dialling a user writes Sorana's membership, then rings the user in the
// direct room in the current and legacy formats, for 60 s. When the user
// joins, the call attaches under the dial's Session ID and language,
// without offering the Agent a ring.
func TestDialUser(t *testing.T) {
	for _, v := range variants {
		t.Run(v.name, func(t *testing.T) {
			f := newDialFixture(t, fixtureOptions{features: v.features, sticky: v.sticky})
			ringing(t, f.dial("dialled", matrix.Dial{User: string(alice), Language: "sk"}))

			ws := f.ownWrites()
			if len(ws) != 2 || ws[0].Delay != 30*time.Second || ws[1].Delay != 0 || ws[1].EventID == "" {
				t.Fatalf("membership writes = %+v, want the delayed leave and the join", ws)
			}
			join := content(t, ws[1])
			if v.sticky {
				tr, _ := join["transports"].(map[string]any)
				pub, _ := tr["published"].([]any)
				if len(pub) != 1 || pub[0].(map[string]any)["livekit_service_url"] != f.jwt.URL {
					t.Fatalf("published transports = %v", tr)
				}
			} else {
				foci, _ := join["foci_preferred"].([]any)
				if len(foci) != 1 || foci[0].(map[string]any)["livekit_service_url"] != f.jwt.URL ||
					foci[0].(map[string]any)["livekit_alias"] != string(f.room) {
					t.Fatalf("foci_preferred = %v", join["foci_preferred"])
				}
			}

			rings := f.writes("org.matrix.msc4075.rtc.notification")
			if len(rings) != 1 || rings[0].Room != f.room {
				t.Fatalf("rings = %+v", rings)
			}
			ring := content(t, rings[0])
			mentions, _ := ring["m.mentions"].(map[string]any)
			rel, _ := ring["m.relates_to"].(map[string]any)
			if ring["notification_type"] != "ring" || ring["lifetime"] != float64(60000) ||
				ring["sender_ts"] != float64(f.clk.Now().UnixMilli()) || !slices.Equal(mentions["user_ids"].([]any), []any{string(alice)}) ||
				rel["rel_type"] != "m.reference" || rel["event_id"] != string(ws[1].EventID) {
				t.Fatalf("ring = %s", rings[0].Content)
			}
			legacy := f.writes("org.matrix.msc4075.call.notify")
			if len(legacy) != 1 {
				t.Fatalf("legacy rings = %+v", legacy)
			}
			if lc := content(t, legacy[0]); lc["notify_type"] != "ring" || lc["application"] != "m.call" {
				t.Fatalf("legacy ring = %s", legacy[0].Content)
			}

			f.join(alice, f.device(), "alice-phone")
			waitFor(t, "the attach", func() bool { return f.host.attachCount() == 1 })
			at, c := f.host.attach(0)
			if at.SessionID != "dialled" || at.Language != "sk" || at.Caller != string(alice) ||
				at.Metadata["matrix.direction"] != "outbound" || at.Metadata["matrix.room_id"] != string(f.room) {
				t.Fatalf("attach = %+v", at)
			}
			purposes := map[livekit.Purpose]bool{}
			for _, ep := range at.Endpoints {
				if ep.URL != sfuURL {
					t.Fatalf("endpoint %v, want our JWT service's SFU", ep)
				}
				purposes[ep.Purpose] = true
			}
			if !purposes[livekit.Publish] || !purposes[livekit.Subscribe] {
				t.Fatalf("endpoints = %v", at.Endpoints)
			}
			waitFor(t, "our first key", func() bool { return len(c.snapshot().installs) == 1 })
			if f.host.ringCount() != 0 {
				t.Fatal("the dialled call was offered to the Agent as a ring")
			}
			if n := len(f.ownWrites()); n != 2 {
				t.Fatalf("%d membership writes, want our one membership kept", n)
			}
			// The ring lifetime has no effect on the answered call.
			f.clk.Advance(time.Minute)
			f.a.Flush()
			if _, ok := f.host.abandonReason("dialled"); ok || len(c.snapshot().ended) != 0 {
				t.Fatal("the answered call ended at the ring's lifetime")
			}
		})
	}
}

// A decline of the ring, in reply to either ring event, ends the dialled
// call with reason call_declined; Sorana leaves.
func TestDialDeclined(t *testing.T) {
	for _, typ := range []string{"org.matrix.msc4075.rtc.notification", "org.matrix.msc4075.call.notify"} {
		t.Run(typ, func(t *testing.T) {
			f := newDialFixture(t, fixtureOptions{features: variants[0].features})
			ringing(t, f.dial("dialled", matrix.Dial{User: string(alice)}))
			ring := f.writes(typ)[0].EventID
			// A decline from someone else is ignored.
			f.hs.Send(bob, "BOBPHONE", f.room, "org.matrix.msc4310.rtc.decline", nil, map[string]any{
				"m.relates_to": map[string]any{"rel_type": "m.reference", "event_id": ring},
			}, 0)
			f.hs.Send(alice, f.device(), f.room, "org.matrix.msc4310.rtc.decline", nil, map[string]any{
				"m.relates_to": map[string]any{"rel_type": "m.reference", "event_id": ring},
			}, 0)
			if r := f.waitAbandoned("dialled"); r != soranav1.SessionStateReason_SESSION_STATE_REASON_CALL_DECLINED {
				t.Fatalf("ended with %v, want CALL_DECLINED", r)
			}
			if len(f.hs.Delayed()) != 0 {
				t.Fatal("Sorana stayed in the declined call")
			}
			sk := "_" + string(matrixtest.UserID) + "_" + string(f.self) + "_m.call"
			if got := string(f.hs.State(f.room, "org.matrix.msc3401.call.member", sk)); got != "{}" {
				t.Fatalf("our membership after the decline = %s", got)
			}
			if f.host.attachCount() != 0 {
				t.Fatal("a declined call attached")
			}
		})
	}
}

// A space of only the user and the assistant is not a direct room: the
// dial rings the direct room beside it.
func TestDialIgnoresSpaces(t *testing.T) {
	f := newDialFixture(t, fixtureOptions{features: variants[0].features})
	f.hs.CreateSpace(alice, matrixtest.UserID)
	ringing(t, f.dial("dialled", matrix.Dial{User: string(alice)}))
	if ws := f.writes("org.matrix.msc4075.rtc.notification"); len(ws) != 1 || ws[0].Room != f.room {
		t.Fatalf("rings = %+v, want one in the direct room", ws)
	}
}

// A ring nobody answers ends after 60 s with reason ring_timeout.
func TestDialRingTimeout(t *testing.T) {
	f := newDialFixture(t, fixtureOptions{features: variants[0].features})
	ringing(t, f.dial("dialled", matrix.Dial{User: string(alice)}))
	f.clk.Advance(59 * time.Second)
	f.a.Flush()
	if _, ok := f.host.abandonReason("dialled"); ok {
		t.Fatal("the ring ended before 60 s")
	}
	f.clk.Advance(time.Second)
	if r := f.waitAbandoned("dialled"); r != soranav1.SessionStateReason_SESSION_STATE_REASON_RING_TIMEOUT {
		t.Fatalf("ended with %v, want RING_TIMEOUT", r)
	}
	waitFor(t, "our leave", func() bool { return len(f.hs.Delayed()) == 0 })
	// The callee joining late starts nothing under the dial.
	f.join(alice, f.device(), "alice-phone")
	f.a.Flush()
	if f.host.attachCount() != 0 {
		t.Fatal("a timed-out dial attached")
	}
}

// CancelDial, the Agent's hangup while ringing, ends the call with
// reason agent_hangup.
func TestDialCancelled(t *testing.T) {
	f := newDialFixture(t, fixtureOptions{features: variants[0].features})
	ringing(t, f.dial("dialled", matrix.Dial{User: string(alice)}))
	f.a.CancelDial("dialled")
	if r := f.waitAbandoned("dialled"); r != soranav1.SessionStateReason_SESSION_STATE_REASON_AGENT_HANGUP {
		t.Fatalf("ended with %v, want AGENT_HANGUP", r)
	}
	waitFor(t, "our leave", func() bool { return len(f.hs.Delayed()) == 0 })
}

// Dials reach only an existing direct room with an allow-listed user, or
// an allow-listed room. Anything else is refused without writing to the
// homeserver, and no room is ever created.
func TestDialRefused(t *testing.T) {
	refusedOutcome := soranav1.CallDialOutcome_CALL_DIAL_OUTCOME_REFUSED
	check := func(t *testing.T, f *fixture, d matrix.Dial, want soranav1.CallDialOutcome) {
		t.Helper()
		if r := f.dial("refused", d); r.Outcome != want {
			t.Fatalf("dial %+v = %+v, want %v", d, r, want)
		}
		if n := f.hs.CreateRoomRequests(); n != 0 {
			t.Fatalf("%d createRoom requests", n)
		}
		if ws := f.hs.Writes(matrixtest.UserID); len(ws) != 0 {
			t.Fatalf("the assistant wrote %+v", ws)
		}
	}
	t.Run("no direct room", func(t *testing.T) {
		f := newDialFixture(t, fixtureOptions{members: []id.UserID{matrixtest.UserID, alice, bob}})
		check(t, f, matrix.Dial{User: string(alice)}, refusedOutcome)
	})
	t.Run("several direct rooms", func(t *testing.T) {
		f := newDialFixture(t, fixtureOptions{})
		f.hs.CreateRoom(matrixtest.UserID, alice)
		check(t, f, matrix.Dial{User: string(alice)}, refusedOutcome)
	})
	t.Run("only a space of the two", func(t *testing.T) {
		f := newDialFixture(t, fixtureOptions{members: []id.UserID{matrixtest.UserID, alice, bob}})
		f.hs.CreateSpace(alice, matrixtest.UserID)
		check(t, f, matrix.Dial{User: string(alice)}, refusedOutcome)
	})
	t.Run("user not allow-listed", func(t *testing.T) {
		f := newDialFixture(t, fixtureOptions{})
		f.hs.CreateRoom(matrixtest.UserID, bob)
		check(t, f, matrix.Dial{User: string(bob)}, refusedOutcome)
	})
	t.Run("room not allow-listed", func(t *testing.T) {
		f := newDialFixture(t, fixtureOptions{})
		check(t, f, matrix.Dial{Room: string(f.room)}, refusedOutcome)
	})
	t.Run("no destination", func(t *testing.T) {
		f := newDialFixture(t, fixtureOptions{})
		check(t, f, matrix.Dial{}, refusedOutcome)
	})
}

// An allow-listed room is rung for everyone in it; the first allow-listed
// user to join is the Session's Participant. A second dial while the
// first rings is already in a call.
func TestDialRoom(t *testing.T) {
	f := newDialFixture(t, fixtureOptions{features: variants[0].features, allowRooms: true,
		members: []id.UserID{matrixtest.UserID, alice, bob}})
	ringing(t, f.dial("dialled", matrix.Dial{Room: string(f.room)}))
	ring := content(t, f.writes("org.matrix.msc4075.rtc.notification")[0])
	if m, _ := ring["m.mentions"].(map[string]any); m["room"] != true {
		t.Fatalf("ring mentions = %v, want the room", ring["m.mentions"])
	}
	if r := f.dial("second", matrix.Dial{Room: string(f.room)}); r.Outcome != soranav1.CallDialOutcome_CALL_DIAL_OUTCOME_ALREADY_IN_CALL {
		t.Fatalf("second dial = %+v, want already in call", r)
	}
	f.join(alice, f.device(), "alice-phone")
	waitFor(t, "the attach", func() bool { return f.host.attachCount() == 1 })
	if at, _ := f.host.attach(0); at.SessionID != "dialled" || at.Caller != string(alice) {
		t.Fatalf("attach = %+v", at)
	}
}
