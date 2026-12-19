package session

import (
	"context"
	"sync/atomic"
	"testing"

	"go.uber.org/goleak"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/testsupport/fake"
	"drkr.io/sorana/internal/testsupport/vclock"
	"drkr.io/sorana/provider"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

func newTestController(t *testing.T) (*controller, *[]*soranav1.EngineMessage) {
	t.Helper()
	var sent []*soranav1.EngineMessage
	cfg := Config{
		ID:    "s1",
		Clock: vclock.New(vclock.NewTracker()),
		Turn:  &fake.TurnDetector{},
		Agent: func(m *soranav1.EngineMessage) { sent = append(sent, m) },
	}
	c := newController(context.Background(), cfg, newListener(cfg, new(atomic.Bool)), newSpeaker(cfg))
	return c, &sent
}

func committed(sent []*soranav1.EngineMessage) []string {
	var texts []string
	for _, m := range sent {
		if tt := m.GetTurnTranscript(); tt.GetCommitted() {
			texts = append(texts, tt.GetText())
		}
	}
	return texts
}

// With the real clock, Stop cannot recall a hesitation expiry already
// posted. Replay never produces that interleaving, so it is tested here: an
// expiry posted before the user resumed must not commit the Turn.
func TestStaleHesitationExpiryIgnored(t *testing.T) {
	c, sent := newTestController(t)
	c.handle(speechStarted{})
	c.handle(vadStopped{score: 0.3, scored: true, segment: 0})
	posted := hesitationExpired{c.hesToken} // timer fired, event in the inbox
	c.handle(transcribed{provider.Transcript{Segment: 0, Text: "hello"}})
	c.handle(speechStarted{}) // user resumes before the event is handled
	c.handle(posted)

	if got := committed(*sent); len(got) != 0 {
		t.Fatalf("stale expiry committed the Turn: %q", got)
	}

	c.handle(vadStopped{score: 0.3, scored: true, segment: 1})
	c.handle(transcribed{provider.Transcript{Segment: 1, Text: "there"}})
	if got := committed(*sent); len(got) != 0 {
		t.Fatalf("Turn committed during the hesitation hold: %q", got)
	}
	c.handle(hesitationExpired{c.hesToken})
	if got := committed(*sent); len(got) != 1 || got[0] != "hello there" {
		t.Fatalf("committed = %q, want [\"hello there\"]", got)
	}
}

// An expiry posted before a Turn committed early must not affect the next
// Turn.
func TestHesitationExpiryAfterCommitIgnored(t *testing.T) {
	c, sent := newTestController(t)
	c.handle(speechStarted{})
	c.handle(vadStopped{score: 0.3, scored: true, segment: 0})
	posted := hesitationExpired{c.hesToken}
	c.handle(speechStarted{})
	c.handle(vadStopped{score: 0.9, scored: true, segment: 1})
	c.handle(transcribed{provider.Transcript{Segment: 0, Text: "one"}})
	c.handle(transcribed{provider.Transcript{Segment: 1, Text: "two"}})
	c.handle(speechStarted{}) // reopens the Turn: nothing was published
	c.handle(vadStopped{score: 0.3, scored: true, segment: 2})
	c.handle(transcribed{provider.Transcript{Segment: 2, Text: "three"}})
	c.handle(posted)

	if got := committed(*sent); len(got) != 1 || got[0] != "one two" {
		t.Fatalf("committed = %q, want only [\"one two\"]", got)
	}
}

// An expiry posted by a released hold must not end a later hold.
func TestStaleHoldExpiryIgnored(t *testing.T) {
	c, sent := newTestController(t)
	hold := agentMessage{&soranav1.AgentMessage{Payload: &soranav1.AgentMessage_TurnHold{TurnHold: &soranav1.TurnHold{}}}}
	release := agentMessage{&soranav1.AgentMessage{Payload: &soranav1.AgentMessage_TurnRelease{TurnRelease: &soranav1.TurnRelease{}}}}
	c.handle(hold)
	posted := holdExpired{c.holdToken} // cap timer fired, event in the inbox
	c.handle(release)
	c.handle(hold)
	c.handle(speechStarted{})
	c.handle(vadStopped{score: 0.9, scored: true, segment: 0})
	c.handle(transcribed{provider.Transcript{Segment: 0, Text: "wait"}})
	c.handle(posted)

	if got := committed(*sent); len(got) != 0 {
		t.Fatalf("stale hold expiry committed the Turn: %q", got)
	}
	c.handle(holdExpired{c.holdToken})
	if got := committed(*sent); len(got) != 1 || got[0] != "wait" {
		t.Fatalf("committed = %q, want [\"wait\"]", got)
	}
}
