package session_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/session"
	"drkr.io/sorana/internal/session/reaction"
	"drkr.io/sorana/internal/testsupport/fake"
	"drkr.io/sorana/internal/testsupport/vclock"
)

// graceRun is a Session on a virtual clock whose Agent never speaks
// unless told to; it records the controller trace and the Agent messages.
type graceRun struct {
	clk   *vclock.Clock
	sess  *session.Session
	trace []string
	sent  []*soranav1.EngineMessage
}

func startGrace(t *testing.T) *graceRun {
	t.Helper()
	tr := vclock.NewTracker()
	clk := vclock.New(tr)
	lib := reaction.NewLibrary()
	for _, k := range []string{reaction.NoticeReconnecting, reaction.NoticeGoodbye} {
		lib.Add(k, reaction.Asset{Band: reaction.Mid, PCM: make([]int16, 9600)}) // 200 ms
	}
	g := &graceRun{clk: clk}
	sess, err := session.Start(context.Background(), session.Config{
		ID:        "s1",
		Clock:     clk,
		Transport: fake.NewTransport(clk, nil),
		VAD:       fake.VAD{Threshold: 500},
		ASR:       &fake.ASR{Clock: clk},
		TTS:       &fake.TTS{Clock: clk, FramesPerRune: 1, ChunkFrames: 25, ChunkEvery: 100 * time.Millisecond},
		Reactions: session.Reactions{Library: lib},
		Agent:     func(m *soranav1.EngineMessage) { g.sent = append(g.sent, m) },
		Trace:     func(l string) { g.trace = append(g.trace, l) },
		Counter:   tr,
	})
	if err != nil {
		t.Fatal(err)
	}
	g.sess = sess
	t.Cleanup(func() { _ = sess.Close() })
	return g
}

func (g *graceRun) run(t *testing.T, d time.Duration) {
	t.Helper()
	if err := g.clk.RunFor(d); err != nil {
		t.Fatal(err)
	}
}

// at returns the virtual time, in ms, of the first trace line containing
// s, or -1.
func (g *graceRun) at(s string) int {
	for _, l := range g.trace {
		if strings.Contains(l, s) {
			var ms int
			for _, c := range strings.TrimSpace(l) {
				if c < '0' || c > '9' {
					break
				}
				ms = ms*10 + int(c-'0')
			}
			return ms
		}
	}
	return -1
}

func (g *graceRun) states(id string) []string {
	var out []string
	for _, m := range g.sent {
		if s := m.GetResponseState(); s.GetResponseId() == id {
			out = append(out, s.GetState().String()+"/"+s.GetReason().String())
		}
	}
	return out
}

func start(id string) *soranav1.AgentMessage {
	return &soranav1.AgentMessage{SessionId: "s1", Payload: &soranav1.AgentMessage_ResponseStart{ResponseStart: &soranav1.ResponseStart{ResponseId: id}}}
}

func delta(id, text string, done bool) []*soranav1.AgentMessage {
	ms := []*soranav1.AgentMessage{{SessionId: "s1", Payload: &soranav1.AgentMessage_ResponseDelta{ResponseDelta: &soranav1.ResponseDelta{ResponseId: id, Text: text}}}}
	if done {
		ms = append(ms, &soranav1.AgentMessage{SessionId: "s1", Payload: &soranav1.AgentMessage_ResponseDone{ResponseDone: &soranav1.ResponseDone{ResponseId: id}}})
	}
	return ms
}

func (g *graceRun) send(ms ...*soranav1.AgentMessage) {
	for _, m := range ms {
		g.sess.Send(m)
	}
}

// Losing the Agent cancels the Response it had not finished, lets the
// finished one play out, plays the reconnecting notice 2 s after detection
// and, when the Grace window expires, the goodbye; then the Session ends.
func TestGraceWindowExpiry(t *testing.T) {
	g := startGrace(t)
	g.send(start("done"))
	g.send(delta("done", "a long finished answer, spoken in full", true)...)
	g.send(start("open"))
	g.send(delta("open", "still writing", false)...)
	g.run(t, 100*time.Millisecond)
	g.sess.AgentLost()
	g.run(t, 40*time.Second)

	cancelled := soranav1.ResponseStateKind_RESPONSE_STATE_KIND_CANCELLED.String() + "/" +
		soranav1.ResponseEndReason_RESPONSE_END_REASON_AGENT_DISCONNECTED.String()
	if got := g.states("open"); !slices.Contains(got, cancelled) {
		t.Errorf("unfinished Response states %v, want %s", got, cancelled)
	}
	completed := soranav1.ResponseStateKind_RESPONSE_STATE_KIND_COMPLETED.String() + "/" +
		soranav1.ResponseEndReason_RESPONSE_END_REASON_UNSPECIFIED.String()
	if got := g.states("done"); !slices.Contains(got, completed) {
		t.Errorf("finished Response states %v, want it to complete during the Grace window", got)
	}
	if got := g.at("notice notice.reconnecting playing"); got < 2100 || got > 2600 {
		t.Errorf("reconnecting notice played at %dms, want from 2100ms, once the finished Response is out", got)
	}
	if got := g.at("notice notice.goodbye playing"); got != 30100 {
		t.Errorf("goodbye played at %dms, want 30100ms", got)
	}
	if got := g.at("goodbye done: session ended"); got <= 30100 || got > 30300 {
		t.Errorf("Session ended at %dms, want once the 200ms goodbye has played", got)
	}
}

// An Agent that resumes within the Grace window keeps the call: no
// notice, no goodbye, and the Session takes new Responses.
func TestAgentResumedWithinGrace(t *testing.T) {
	g := startGrace(t)
	g.run(t, 100*time.Millisecond)
	g.sess.AgentLost()
	g.run(t, 1500*time.Millisecond)
	g.sess.AgentResumed()
	g.run(t, 40*time.Second)
	if got := g.at("notice"); got >= 0 {
		t.Errorf("a notice played after a resume within 2s: %v", g.trace)
	}
	g.send(start("r1"))
	g.send(delta("r1", "back again", true)...)
	g.run(t, 5*time.Second)
	want := soranav1.ResponseStateKind_RESPONSE_STATE_KIND_COMPLETED.String() + "/" +
		soranav1.ResponseEndReason_RESPONSE_END_REASON_UNSPECIFIED.String()
	if got := g.states("r1"); !slices.Contains(got, want) {
		t.Errorf("Response after resume: states %v, want %s", got, want)
	}
}

// AgentGone ends the Session at once with the goodbye.
func TestAgentGone(t *testing.T) {
	g := startGrace(t)
	g.run(t, 100*time.Millisecond)
	g.sess.AgentGone()
	g.run(t, time.Second)
	if got := g.at("notice notice.goodbye playing"); got != 100 {
		t.Errorf("goodbye played at %dms, want 100ms", got)
	}
	if got := g.at("goodbye done: session ended"); got <= 100 || got > 300 {
		t.Errorf("Session ended at %dms, want once the 200ms goodbye has played", got)
	}
	if got := g.at("notice notice.reconnecting"); got >= 0 {
		t.Errorf("reconnecting notice played for a Session that is gone")
	}
}

// A response.delta that would leave more than the text limit waiting to
// be synthesised is rejected whole with session.error; a smaller one is
// taken.
func TestTextLimit(t *testing.T) {
	g := startGrace(t)
	g.send(start("r1"))
	g.send(delta("r1", strings.Repeat("a", 4001), false)...)
	g.send(delta("r1", strings.Repeat("a", 4000), false)...)
	g.run(t, 100*time.Millisecond)
	var errs []string
	for _, m := range g.sent {
		if e := m.GetSessionError(); e != nil {
			errs = append(errs, e.GetCode().String()+"/"+e.GetRefId())
		}
	}
	want := []string{soranav1.SessionErrorCode_SESSION_ERROR_CODE_TEXT_LIMIT.String() + "/r1"}
	if !slices.Equal(errs, want) {
		t.Errorf("session errors %v, want %v", errs, want)
	}
}
