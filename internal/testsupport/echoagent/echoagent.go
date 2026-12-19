// Package echoagent is the engine's internal test Agent. It speaks the
// generated sorana.v1 types in process and answers every committed Turn by
// repeating its transcript as one Response. It answers a turn.draft the
// same way, with the Draft's revision, and does not answer a commit that
// confirms that Draft again.
package echoagent

import (
	"fmt"
	"time"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/clock"
)

// Agent echoes committed Turns after a modelled latency. Replies go through
// the Clock, so each reply is its own replay step.
type Agent struct {
	clk     clock.Clock
	latency time.Duration
	send    func(*soranav1.AgentMessage)
	// drafted maps each Turn to the last Draft revision answered. Only
	// Deliver touches it.
	drafted map[string]uint64
}

// New returns an Agent that replies latency after each committed Turn.
func New(clk clock.Clock, latency time.Duration) *Agent {
	return &Agent{clk: clk, latency: latency}
}

// Connect sets where the Agent's messages go, typically Session.Send. Call
// it before the Session can emit its first message.
func (a *Agent) Connect(send func(*soranav1.AgentMessage)) { a.send = send }

// Deliver takes one engine message. It never blocks.
func (a *Agent) Deliver(m *soranav1.EngineMessage) {
	if d := m.GetTurnDraft(); d != nil {
		if a.drafted == nil {
			a.drafted = map[string]uint64{}
		}
		a.drafted[d.GetTurnId()] = d.GetRevision()
		rid := fmt.Sprintf("draft-%s.%d", d.GetTurnId(), d.GetRevision())
		a.reply(m.GetSessionId(), &soranav1.ResponseStart{ResponseId: rid, TurnId: d.GetTurnId(), DraftRevision: d.GetRevision()}, d.GetText())
		return
	}
	tt := m.GetTurnTranscript()
	if tt == nil || !tt.GetCommitted() || tt.GetText() == "" {
		return
	}
	if c := tt.GetConfirmedDraftRevision(); c != 0 && a.drafted[tt.GetTurnId()] == c {
		return // the Draft's Response plays: no second dispatch
	}
	// Response IDs are unique within the Session: a reopened Turn's later
	// revision gets its own.
	rid := "echo-" + tt.GetTurnId()
	if rev := tt.GetRevision(); rev > 1 {
		rid = fmt.Sprintf("%s.%d", rid, rev)
	}
	a.reply(m.GetSessionId(), &soranav1.ResponseStart{ResponseId: rid, TurnId: tt.GetTurnId()}, tt.GetText())
}

// reply sends start, then text as one delta, then done, after the
// Agent's latency.
func (a *Agent) reply(sid string, start *soranav1.ResponseStart, text string) {
	rid := start.GetResponseId()
	a.clk.AfterFunc(a.latency, func() {
		a.send(&soranav1.AgentMessage{SessionId: sid, Payload: &soranav1.AgentMessage_ResponseStart{
			ResponseStart: start,
		}})
		a.send(&soranav1.AgentMessage{SessionId: sid, Payload: &soranav1.AgentMessage_ResponseDelta{
			ResponseDelta: &soranav1.ResponseDelta{ResponseId: rid, Offset: 0, Text: text},
		}})
		a.send(&soranav1.AgentMessage{SessionId: sid, Payload: &soranav1.AgentMessage_ResponseDone{
			ResponseDone: &soranav1.ResponseDone{ResponseId: rid},
		}})
	})
}
