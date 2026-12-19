package replay

import (
	"errors"
	"fmt"
	"strings"
	"time"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/core"
	"drkr.io/sorana/internal/provider/perr"
	"drkr.io/sorana/internal/provider/policy"
	"drkr.io/sorana/internal/provider/transcribe"
	"drkr.io/sorana/internal/testsupport/fake"
	"drkr.io/sorana/internal/testsupport/vclock"
	"drkr.io/sorana/internal/usage"
)

// meteredProviders replaces cfg's ASR and TTS with the scenario's fakes,
// named "fake", under the reliability policy, metered by a new Ledger it
// sets as cfg.Usage. The caller closes the Ledger.
func meteredProviders(cfg *core.Config, s Scenario, clk *vclock.Clock, tr *vclock.Tracker) (*usage.Ledger, error) {
	o := *s.Usage
	o.Clock = clk
	ledger, err := usage.New(o)
	if err != nil {
		return nil, err
	}
	mon := policy.NewMonitor(clk, 0, nil)
	meter := s.Timelines.Meter(ledger)
	asr, err := policy.NewASR(policy.ASROptions{
		Entries: []policy.ASREntry{{Entry: policy.Entry{Name: "fake"}, Batch: &fake.BatchASR{
			Texts: s.Transcripts, Errs: s.ASRErrors, Latency: s.ASRLatency, Sleep: clk.Sleep,
		}}},
		Monitor: mon, Clock: clk, Meter: meter,
		Batch: transcribe.BatchOptions{Counter: tr},
	})
	if err != nil {
		return nil, err
	}
	tts, err := policy.NewTTS(policy.TTSOptions{
		Entries: []policy.TTSEntry{{Entry: policy.Entry{Name: "fake"}, Synth: cfg.TTS}},
		Monitor: mon, Clock: clk, Meter: meter,
	})
	if err != nil {
		return nil, err
	}
	cfg.ASR, cfg.TTS, cfg.Usage = asr, tts, ledger
	return ledger, nil
}

// describeUsage renders a usage.summary on one line, amounts to six
// decimal places.
func describeUsage(u *soranav1.UsageSummary) string {
	var b strings.Builder
	fmt.Fprintf(&b, "usage.summary final=%t elapsed_ms=%d", u.GetFinal(), u.GetElapsedMs())
	for _, p := range u.GetProviders() {
		fmt.Fprintf(&b, " [%s/%s requests=%d retries=%d errors=%d audio_ms=%d duplicate_audio_ms=%d characters=%d duplicate_characters=%d synthesized_ms=%d cancelled=%d discarded_ms=%d%s]",
			kindName(p.GetKind()), p.GetProvider(), p.GetRequests(), p.GetRetries(), p.GetErrors(),
			p.GetAudioMs(), p.GetDuplicateAudioMs(), p.GetCharacters(), p.GetDuplicateCharacters(),
			p.GetSynthesizedMs(), p.GetCancelledRequests(), p.GetDiscardedAudioMs(), cost(p.GetEstimatedCost()))
	}
	for _, a := range u.GetAgent() {
		fmt.Fprintf(&b, " [agent/%s reports=%d input=%d output=%d cache_read=%d cache_write=%d%s]",
			a.GetModel(), a.GetReports(), a.GetInputTokens(), a.GetOutputTokens(),
			a.GetCacheReadTokens(), a.GetCacheWriteTokens(), cost(a.GetEstimatedCost()))
	}
	if sp := u.GetSpeculation(); sp != nil {
		fmt.Fprintf(&b, " [speculation offered=%d confirmed=%d discarded=%d]",
			sp.GetDraftsOffered(), sp.GetDraftsConfirmed(), sp.GetDraftsDiscarded())
	}
	for _, g := range u.GetBudgets() {
		who := kindName(g.GetKind()) + "/" + g.GetProvider()
		if unit := g.GetUnit(); unit == soranav1.BudgetUnit_BUDGET_UNIT_DRAFTS || unit == soranav1.BudgetUnit_BUDGET_UNIT_DISCARDED_DRAFTS {
			who = "speculation"
		}
		fmt.Fprintf(&b, " [budget %s %s %s used=%.6f limit=%.6f enforced=%t exceeded=%t]",
			strings.ToLower(strings.TrimPrefix(g.GetScope().String(), "BUDGET_SCOPE_")),
			who,
			strings.ToLower(strings.TrimPrefix(g.GetUnit().String(), "BUDGET_UNIT_")),
			g.GetUsed(), g.GetLimit(), g.GetEnforced(), g.GetExceeded())
	}
	b.WriteString(cost(u.GetEstimatedCost()))
	return b.String()
}

func kindName(k soranav1.ProviderKind) string {
	if k == soranav1.ProviderKind_PROVIDER_KIND_UNSPECIFIED {
		return "agent"
	}
	return strings.ToLower(strings.TrimPrefix(k.String(), "PROVIDER_KIND_"))
}

func cost(c *soranav1.CostEstimate) string {
	if c == nil {
		return ""
	}
	return fmt.Sprintf(" estimate=%.6f%s", c.GetAmount(), c.GetCurrency())
}

// prices is the replays' price table.
func prices() *usage.Options {
	return &usage.Options{
		Currency: "EUR",
		Providers: []usage.Provider{
			{Kind: perr.ASR, Name: "fake", Price: usage.Price{AudioMinute: 0.006},
				Session: usage.Budget{Audio: 10 * time.Minute}},
			{Kind: perr.TTS, Name: "fake", Price: usage.Price{MillionCharacters: 15}},
		},
		Agent: []usage.Model{{Name: "m1",
			Price:         usage.TokenPrice{MillionInput: 3, MillionOutput: 15},
			SessionTokens: 1000}},
	}
}

// usageReport is the Agent's usage.report for a Response.
func usageReport(at time.Duration, response string, in, out uint64) Step {
	cr := uint64(100)
	return Step{At: at, Msg: &soranav1.AgentMessage{Payload: &soranav1.AgentMessage_UsageReport{
		UsageReport: &soranav1.UsageReport{ResponseId: response, Model: "m1",
			InputTokens: in, OutputTokens: out, CacheReadTokens: &cr},
	}}}
}

// UsageRetry: the Echo Turn's first segment fails with a 503 and its one
// retry succeeds, so that segment's audio is sent twice. The Agent
// reports its tokens twice. usage.summary goes out at 60 s and at the
// end.
func UsageRetry() Scenario {
	s := Echo()
	s.Transcripts = []string{"", "hello there", "how are you"}
	s.ASRErrors = []error{&perr.Error{Kind: perr.ASR, Provider: "fake", Class: perr.Transient, Status: 503,
		Err: errors.New("unavailable")}}
	s.Script = []Step{usageReport(5*time.Second, "echo-t1", 600, 50), usageReport(6*time.Second, "echo-t1", 400, 20)}
	s.Usage = prices()
	s.Duration = 61 * time.Second
	return s
}

// UsageDiscarded: BargeIn, metered. The interrupted Response's synthesis
// is cancelled before its second Segment is in, and the audio it had
// received beyond what was published is discarded.
func UsageDiscarded() Scenario {
	s := BargeIn()
	s.Usage = prices()
	return s
}

// UsageASRDiscarded: the user says "hello" and hesitates; the segment is
// transcribed, but a second participant joins before the Turn commits.
// The Turn is dropped, so its transcribed audio is discarded. Once the
// participant leaves, the user's next Turn is answered.
func UsageASRDiscarded() Scenario {
	var in fake.Fixture
	in.Silence(500 * ms).Speech(700 * ms).Silence(1300 * ms).Speech(1000 * ms).Silence(3 * time.Second)
	return Scenario{
		Inbound:      in.PCM(),
		EndOfTurn:    []float32{0.30, 0.90},
		Transcripts:  []string{"hello", "again"},
		ASRLatency:   250 * ms,
		AgentLatency: 400 * ms,
		Participants: []ParticipantStep{{At: 2000 * ms, Identity: "guest"}, {At: 2200 * ms, Identity: "guest", Left: true}},
		TTS:          shortTTS,
		Usage:        prices(),
		Duration:     6500 * ms,
	}
}

// UsageSessionBudget: the TTS's Session budget is three characters. The
// first reply, "one", is synthesised in full and spends it; the reply to
// the next Turn finds the provider exhausted for the Session and the
// Session becomes listening-only.
func UsageSessionBudget() Scenario {
	var in fake.Fixture
	in.Silence(500 * ms).Speech(1000 * ms).Silence(4000 * ms).Speech(1000 * ms).Silence(2500 * ms)
	s := userTurn("", 9*time.Second)
	s.Inbound = in.PCM()
	s.EndOfTurn = []float32{0.90, 0.90}
	s.Transcripts = []string{"one", "two"}
	s.TTS = shortTTS
	s.Usage = prices()
	s.Usage.Providers[1].Session = usage.Budget{Characters: 3}
	return s
}
