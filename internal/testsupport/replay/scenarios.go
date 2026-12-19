package replay

import (
	"time"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/expression"
	"drkr.io/sorana/internal/session"
	"drkr.io/sorana/internal/testsupport/fake"
	"drkr.io/sorana/provider"
)

const ms = time.Millisecond

// shortTTS synthesises one 20 ms frame per code point, so replies end well
// before the user speaks again.
var shortTTS = fake.TTS{FramesPerRune: 1, ChunkFrames: 25, FirstAudio: 150 * ms, ChunkEvery: 300 * ms}

// longTTS synthesises three frames per code point, so the user can speak
// over the reply.
var longTTS = fake.TTS{FramesPerRune: 3, ChunkFrames: 25, FirstAudio: 150 * ms, ChunkEvery: 300 * ms}

// Named is a scenario with the name of its golden log.
type Named struct {
	Name string
	New  func() Scenario
}

// Scenarios lists every Seam A scenario, one per turn-taking rule, in
// golden-log order.
func Scenarios() []Named {
	return []Named{
		{"echo", Echo},
		{"commit", Commit},
		{"hesitation", Hesitation},
		{"hint", Hint},
		{"language", Language},
		{"reopen", Reopen},
		{"hold", Hold},
		{"backchannel", Backchannel},
		{"interruption", Interruption},
		{"bargein", BargeIn},
		{"timestamps", Timestamps},
		{"words", Words},
		{"false_interruption", FalseInterruption},
		{"flush", Flush},
		{"pause", Pause},
		{"expressions", Expressions},
		{"hangup", Hangup},
		{"queue_order", QueueOrder},
		{"superseded", Superseded},
		{"floor_gap", FloorGap},
		{"ttl", TTL},
		{"pause_cap", PauseCap},
		{"pending_limit", PendingLimit},
		{"reaction_gap", ReactionGap},
		{"reaction_ttl", ReactionTTL},
		{"reaction_cooldown", ReactionCooldown},
		{"reaction_unavailable", ReactionUnavailable},
		{"backchannel_auto", BackchannelAuto},
		{"greeting", Greeting},
		{"notices", Notices},
		{"sorry", Sorry},
		{"multiparty_resume", MultipartyResume},
		{"multiparty_end", MultipartyEnd},
		{"acoustic", Acoustic},
		{"asr_gap", ASRGap},
		{"asr_dropped", ASRDropped},
		{"asr_exhausted", ASRExhausted},
		{"tts_exhausted", TTSExhausted},
		{"usage_retry", UsageRetry},
		{"usage_discarded", UsageDiscarded},
		{"usage_asr_discarded", UsageASRDiscarded},
		{"usage_session_budget", UsageSessionBudget},
		{"agent_hangup", AgentHangup},
		{"detach", Detach},
		{"shutdown", Shutdown},
		{"shutdown_long_goodbye", ShutdownLongGoodbye},
		{"draft_confirmed", DraftConfirmed},
		{"draft_discarded", DraftDiscarded},
		{"draft_budget", DraftBudget},
		{"draft_day_cap", DraftDayCap},
		{"shadow_speculation", ShadowSpeculation},
	}
}

// weather is a three-sentence unsolicited Response: 77 code points cut
// into two Segments, the first ending after "warm. " at 50.
const weather = "Hello there. The weather today is sunny and warm. Tomorrow brings light rain."

// respond returns the Agent's whole unsolicited Response id at one time.
func respond(at time.Duration, id, text string, exprs ...*soranav1.Expression) []Step {
	return []Step{
		{At: at, Msg: &soranav1.AgentMessage{Payload: &soranav1.AgentMessage_ResponseStart{
			ResponseStart: &soranav1.ResponseStart{ResponseId: id},
		}}},
		{At: at, Msg: &soranav1.AgentMessage{Payload: &soranav1.AgentMessage_ResponseDelta{
			ResponseDelta: &soranav1.ResponseDelta{ResponseId: id, Text: text, Expressions: exprs},
		}}},
		{At: at, Msg: &soranav1.AgentMessage{Payload: &soranav1.AgentMessage_ResponseDone{
			ResponseDone: &soranav1.ResponseDone{ResponseId: id},
		}}},
	}
}

// BargeIn: the Agent speaks an unsolicited Response from 350 ms; the SFU
// round trip is 100 ms. The user speaks over it from 2000 ms: playback is
// ducked and paused at the onset, and the interruption is final 500 ms
// later. The Generation is swapped and flushed, and the Delivery report
// says what was heard: the audio published before the pause, less half the
// round trip and the 200 ms playout allowance, interpolated over the first
// Segment's audio and rounded down to a word.
func BargeIn() Scenario {
	var in fake.Fixture
	in.Silence(2000 * ms).Speech(1200 * ms).Silence(3 * time.Second)
	return Scenario{
		Inbound:      in.PCM(),
		EndOfTurn:    []float32{0.90},
		Transcripts:  []string{"stop"},
		ASRLatency:   250 * ms,
		AgentLatency: 400 * ms,
		Script:       respond(200*ms, "r1", weather),
		Network:      []NetworkStep{{At: 0, RTT: 100 * ms}},
		TTS:          longTTS,
		Duration:     7 * time.Second,
	}
}

// Timestamps: as BargeIn, without a measured round trip, and the TTS sends
// word timestamps: the heard offset is the last word whose audio ended
// before the heard position.
func Timestamps() Scenario {
	s := BargeIn()
	s.Network = nil
	s.TTS.Words = true
	return s
}

// Words: with a streaming ASR that sends partials, speech during playback
// makes the interruption final at its second word, before the 500 ms
// threshold. Partials of the user's first Turn, while nothing plays, are
// ignored.
func Words() Scenario {
	var in fake.Fixture
	in.Silence(500 * ms).Speech(1000 * ms).Silence(1500 * ms).
		Speech(1200 * ms).Silence(4 * time.Second)
	return Scenario{
		Inbound:   in.PCM(),
		EndOfTurn: []float32{0.90, 0.90},
		Stream: []provider.Transcript{
			{Text: "hello there how are you"},
			{Text: "wait stop"},
		},
		WordEvery:    150 * ms,
		ASRLatency:   50 * ms,
		AgentLatency: 400 * ms,
		TTS:          longTTS,
		Duration:     8 * time.Second,
	}
}

// FalseInterruption: the user coughs for 300 ms during an unsolicited
// Response. Playback is ducked and paused at the onset; no Turn starts, so
// 2.0 s after the onset the volume is restored and the same Generation
// resumes where it stopped. The Response completes with no Delivery
// report, and nothing is transcribed.
func FalseInterruption() Scenario {
	var in fake.Fixture
	in.Silence(2000 * ms).Speech(300 * ms).Silence(6 * time.Second)
	return Scenario{
		Inbound:  in.PCM(),
		Script:   respond(200*ms, "r1", weather),
		TTS:      longTTS,
		Duration: 8 * time.Second,
	}
}

// Flush: the TTS keeps delivering audio after its synthesis is cancelled.
// The Agent cancels its Response at 1500 ms and starts another. Every late
// chunk of the cancelled Generation is dropped by the speaker, so no stale
// frame is published after the flush; the cancelled Response gets a
// Delivery report.
func Flush() Scenario {
	tts := longTTS
	tts.IgnoreCancel = true
	script := respond(200*ms, "r1", weather)
	script = append(script, Step{At: 1500 * ms, Msg: &soranav1.AgentMessage{Payload: &soranav1.AgentMessage_ResponseCancel{
		ResponseCancel: &soranav1.ResponseCancel{ResponseId: "r1"},
	}}})
	script = append(script, respond(1500*ms, "r2", "Sorry, go on.")...)
	return Scenario{
		Script:   script,
		TTS:      tts,
		Duration: 4 * time.Second,
	}
}

// Pause: the Agent pauses its Response at 1000 ms and resumes it at
// 2000 ms under the same Generation, then stops it at 3000 ms: the rest is
// flushed and a Delivery report follows.
func Pause() Scenario {
	pb := func(at time.Duration, m *soranav1.AgentMessage) Step { return Step{At: at, Msg: m} }
	script := append(respond(200*ms, "r1", weather),
		pb(1000*ms, &soranav1.AgentMessage{Payload: &soranav1.AgentMessage_PlaybackPause{PlaybackPause: &soranav1.PlaybackPause{}}}),
		pb(2000*ms, &soranav1.AgentMessage{Payload: &soranav1.AgentMessage_PlaybackResume{PlaybackResume: &soranav1.PlaybackResume{ResponseId: "r1"}}}),
		pb(3000*ms, &soranav1.AgentMessage{Payload: &soranav1.AgentMessage_PlaybackStop{PlaybackStop: &soranav1.PlaybackStop{}}}),
	)
	return Scenario{
		Script:   script,
		TTS:      longTTS,
		Duration: 5 * time.Second,
	}
}

// Expressions: a delta carries Markdown and three Expressions. The voice
// supports non-verbal sounds only, so it drops the emotion; the engine
// drops the one of no kind. The Markdown is not spoken: the Response's
// audio covers the 37 code points of its two Segments' speakable text, not
// the 42 of the original.
func Expressions() Scenario {
	tts := shortTTS
	tts.Expressions = []expression.Kind{expression.Nonverbal}
	return Scenario{
		Script: respond(200*ms, "r1", "Ha, that is **funny**! Let me think again.",
			&soranav1.Expression{Kind: soranav1.ExpressionKind_EXPRESSION_KIND_NONVERBAL, Value: "laugh"},
			&soranav1.Expression{Kind: soranav1.ExpressionKind_EXPRESSION_KIND_EMOTION, Value: "amused", Offset: 4},
			&soranav1.Expression{Offset: 12},
		),
		TTS:      tts,
		Duration: 3 * time.Second,
	}
}

// Hangup: the Session ends at 2000 ms while a Response is speaking. It
// ends as cancelled with reason hangup, and its Delivery report uses the
// speaker's last reported position.
func Hangup() Scenario {
	return Scenario{
		Script:   respond(200*ms, "r1", weather),
		TTS:      longTTS,
		Duration: 2 * time.Second,
	}
}

// Commit: the turn detector scores 0.90 at the VAD stop, 300 ms after
// speech ends, so the Turn commits as soon as its transcript arrives.
func Commit() Scenario {
	var in fake.Fixture
	in.Silence(500 * ms).Speech(1000 * ms).Silence(3 * time.Second)
	return Scenario{
		Inbound:      in.PCM(),
		EndOfTurn:    []float32{0.90},
		Transcripts:  []string{"hello"},
		ASRLatency:   250 * ms,
		AgentLatency: 400 * ms,
		TTS:          shortTTS,
		Duration:     5 * time.Second,
	}
}

// Hesitation: the turn detector scores 0.20, so the Turn commits only when
// the silence reaches the 2.0 s hesitation timeout.
func Hesitation() Scenario {
	s := Commit()
	s.EndOfTurn = []float32{0.20}
	s.Duration = 6 * time.Second
	return s
}

// Hint: without a turn detector, Turns wait for the hesitation timeout, but
// the streaming ASR's endpointing hint brings the commit forward to when the
// hint arrives after the VAD stop. A hint that arrives after the user has
// resumed speaking is ignored.
func Hint() Scenario {
	var in fake.Fixture
	in.Silence(500 * ms).Speech(1000 * ms).Silence(400 * ms).Speech(800 * ms).Silence(3 * time.Second)
	return Scenario{
		Inbound:        in.PCM(),
		NoTurnDetector: true,
		Stream: []provider.Transcript{
			{Text: "book a table", Endpoint: true},
			{Text: "for two", Endpoint: true},
		},
		ASRLatency:   250 * ms,
		AgentLatency: 400 * ms,
		TTS:          shortTTS,
		Duration:     6 * time.Second,
	}
}

// Language: the Session starts in the default language, English. The
// streaming ASR detects Slovak in the first segment; Slovak is not on the
// turn detector's allow-list, so the second Turn is not scored and commits
// on the hesitation timeout. The Agent then sets en-GB, which matches the
// allow-list on its primary subtag, and the third Turn commits at its VAD
// stop again.
func Language() Scenario {
	var in fake.Fixture
	in.Silence(500 * ms).Speech(800 * ms).Silence(2200 * ms).
		Speech(800 * ms).Silence(4 * time.Second).
		Speech(800 * ms).Silence(2 * time.Second)
	return Scenario{
		Inbound:   in.PCM(),
		EndOfTurn: []float32{0.90, 0.90},
		Stream: []provider.Transcript{
			{Text: "ahoj", Language: "sk"},
			{Text: "ako sa mas", Language: "sk"},
			{Text: "hello"},
		},
		ASRLatency:   250 * ms,
		AgentLatency: 400 * ms,
		Script: []Step{{At: 7 * time.Second, Msg: &soranav1.AgentMessage{Payload: &soranav1.AgentMessage_SessionSetLanguage{
			SessionSetLanguage: &soranav1.SessionSetLanguage{Language: "en-GB"},
		}}}},
		TTS:      shortTTS,
		Duration: 12 * time.Second,
	}
}

// Reopen: the first Turn commits, the echo Response opens synthesis, and
// the user resumes before any of its audio is published. The Turn reopens,
// its Response is superseded, and the reopened Turn ignores the turn
// detector: it commits revision 2 on the hesitation timeout. When the user
// speaks again before that reply is published, the Turn does not reopen a
// second time: a new Turn starts and interrupts the unpublished reply.
func Reopen() Scenario {
	var in fake.Fixture
	in.Silence(500 * ms).Speech(1000 * ms).Silence(740 * ms).
		Speech(800 * ms).Silence(2140 * ms).
		Speech(600 * ms).Silence(3 * time.Second)
	return Scenario{
		Inbound:      in.PCM(),
		EndOfTurn:    []float32{0.90, 0.90},
		Transcripts:  []string{"book a table", "for two", "no wait"},
		ASRLatency:   250 * ms,
		AgentLatency: 100 * ms,
		TTS:          fake.TTS{FramesPerRune: 1, ChunkFrames: 25, FirstAudio: 300 * ms, ChunkEvery: 300 * ms},
		Duration:     10 * time.Second,
	}
}

// Hold: the Agent holds before the user speaks. The Turn is judged
// complete twice, the hold persisting while the user resumes, and commits
// only when the Agent releases it. A second hold is never released and ends
// at its configured 4 s cap, when the waiting Turn commits.
func Hold() Scenario {
	var in fake.Fixture
	in.Silence(500 * ms).Speech(1000 * ms).Silence(1000 * ms).Speech(600 * ms).Silence(3400 * ms).
		Speech(800 * ms).Silence(5 * time.Second)
	hold := &soranav1.AgentMessage{Payload: &soranav1.AgentMessage_TurnHold{TurnHold: &soranav1.TurnHold{}}}
	return Scenario{
		Inbound:     in.PCM(),
		EndOfTurn:   []float32{0.90, 0.90, 0.90},
		Transcripts: []string{"wait", "let me think", "ok"},
		ASRLatency:  250 * ms,
		Script: []Step{
			{At: 100 * ms, Msg: hold},
			{At: 3800 * ms, Msg: &soranav1.AgentMessage{Payload: &soranav1.AgentMessage_TurnRelease{TurnRelease: &soranav1.TurnRelease{}}}},
			{At: 6000 * ms, Msg: &soranav1.AgentMessage{Payload: &soranav1.AgentMessage_TurnHold{TurnHold: &soranav1.TurnHold{}}}},
		},
		AgentLatency: 400 * ms,
		TurnTaking:   session.TurnTaking{HoldCap: 4 * time.Second},
		TTS:          shortTTS,
		Duration:     12 * time.Second,
	}
}

// Backchannel: during the echo reply the user says "mhm" twice, each below
// the 500 ms final-interruption threshold. The first ducks and pauses the
// reply; the second, inside the false-interruption window, restarts it.
// Both are counted as user backchannels; neither starts a Turn nor reaches
// ASR (whose script holds one transcript). 2.0 s after the second onset
// the reply resumes under the same Generation and plays to completion.
func Backchannel() Scenario {
	var in fake.Fixture
	in.Silence(500 * ms).Speech(1000 * ms).Silence(1200 * ms).
		Speech(300 * ms).Silence(400 * ms).Speech(400 * ms).Silence(3 * time.Second)
	return Scenario{
		Inbound:      in.PCM(),
		EndOfTurn:    []float32{0.90},
		Transcripts:  []string{"hello there how are you"},
		ASRLatency:   250 * ms,
		AgentLatency: 400 * ms,
		TTS:          longTTS,
		Duration:     7 * time.Second,
	}
}

// Interruption: during the echo reply the user speaks for 1.2 s. Playback
// pauses at the onset; the Turn starts only once the speech passes the
// 500 ms final-interruption threshold. It interrupts the reply, whose
// Generation is flushed, and the new Turn commits and is answered.
func Interruption() Scenario {
	var in fake.Fixture
	in.Silence(500 * ms).Speech(1000 * ms).Silence(1500 * ms).
		Speech(1200 * ms).Silence(4 * time.Second)
	return Scenario{
		Inbound:      in.PCM(),
		EndOfTurn:    []float32{0.90, 0.90},
		Transcripts:  []string{"hello there how are you", "stop"},
		ASRLatency:   250 * ms,
		AgentLatency: 400 * ms,
		TTS:          longTTS,
		Duration:     8 * time.Second,
	}
}
