package replay

import (
	"time"

	"drkr.io/sorana/internal/session"
	"drkr.io/sorana/internal/testsupport/fake"
	"drkr.io/sorana/internal/usage"
)

// speculating is a Session that offers Drafts, at most max, to an Agent
// that takes them, metered with the Session Draft budget.
func speculating(s Scenario, max int) Scenario {
	s.Speculation = session.Speculation{Enabled: true, MaxDrafts: max, Presynthesize: true}
	s.Drafts = true
	s.Usage = prices()
	s.Usage.Drafts = usage.DraftBudget{Session: usage.DraftLimits{Drafts: uint64(max)}}
	return s
}

// hesitant: the user says one thing and pauses; the turn detector scores
// the VAD stop 0.40, inside the trigger band (0.3, 0.5], so the Turn
// waits for the 2.0 s hesitation timeout.
func hesitant() Scenario {
	var in fake.Fixture
	in.Silence(500 * ms).Speech(1000 * ms).Silence(4 * time.Second)
	return Scenario{
		Inbound:      in.PCM(),
		EndOfTurn:    []float32{0.40},
		Transcripts:  []string{"book a table"},
		ASRLatency:   250 * ms,
		AgentLatency: 400 * ms,
		TTS:          shortTTS,
		Duration:     6 * time.Second,
	}
}

// DraftConfirmed: the hesitating Turn's transcript is offered as a Draft
// (revision 1) as soon as it is in. The echo Agent answers it; the
// Response is held, and its first Segment is pre-synthesised while the
// Turn waits. The hesitation timeout commits revision 2 with the same
// text, confirming the Draft: the held Response plays at once from the
// pre-synthesised audio, and the Agent does not dispatch again.
func DraftConfirmed() Scenario {
	return speculating(hesitant(), 2)
}

// DraftDiscarded: the user resumes after the Draft is offered and says
// more. The new segment's transcript discards the Draft: the held
// Response ends cancelled with draft_mismatch, its pre-synthesised audio
// counts as discarded TTS work, and the commit answers the whole Turn
// normally.
func DraftDiscarded() Scenario {
	var in fake.Fixture
	in.Silence(500 * ms).Speech(1000 * ms).Silence(800 * ms).Speech(700 * ms).Silence(3 * time.Second)
	s := hesitant()
	s.Inbound = in.PCM()
	s.EndOfTurn = []float32{0.40, 0.90}
	s.Transcripts = []string{"book a table", "for two"}
	return speculating(s, 2)
}

// DraftBudget: the Session may offer one Draft. The first hesitating Turn
// spends it and is confirmed; at the second, speculation turns off for
// the Session and the Turn is answered after its commit.
func DraftBudget() Scenario {
	var in fake.Fixture
	in.Silence(500 * ms).Speech(1000 * ms).Silence(3500 * ms).Speech(1000 * ms).Silence(4 * time.Second)
	s := hesitant()
	s.Inbound = in.PCM()
	s.EndOfTurn = []float32{0.40, 0.40}
	s.Transcripts = []string{"one", "two"}
	s.Duration = 10 * time.Second
	return speculating(s, 1)
}

// DraftDayCap: the daemon's per-day Draft cap is spent when the Turn
// would be drafted, so no Draft is offered and the Turn is answered after
// its commit.
func DraftDayCap() Scenario {
	s := speculating(hesitant(), 2)
	s.DraftsSpent = []time.Duration{2050 * ms}
	return s
}

// ShadowSpeculation: the Agent takes no Drafts, so speculation runs in
// shadow mode only, with telemetry. The first Turn hesitates (0.40) and
// commits the shadow Draft's text: a hit. The second hesitates (0.45),
// then the user says more, so its shadow Draft is a miss. The event log
// matches a Session without speculation.
func ShadowSpeculation() Scenario {
	var in fake.Fixture
	in.Silence(500 * ms).Speech(1000 * ms).Silence(3500 * ms).
		Speech(800 * ms).Silence(800 * ms).Speech(700 * ms).Silence(3 * time.Second)
	s := hesitant()
	s.Inbound = in.PCM()
	s.EndOfTurn = []float32{0.40, 0.45, 0.90}
	s.Transcripts = []string{"book a table", "for two", "people"}
	s.Duration = 11 * time.Second
	return s
}
