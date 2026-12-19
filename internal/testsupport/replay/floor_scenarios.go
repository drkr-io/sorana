package replay

import (
	"time"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/session"
	"drkr.io/sorana/internal/session/reaction"
	"drkr.io/sorana/internal/testsupport/fake"
)

const (
	background   = soranav1.ResponsePriority_RESPONSE_PRIORITY_BACKGROUND
	notification = soranav1.ResponsePriority_RESPONSE_PRIORITY_NOTIFICATION
)

// respondWith returns the Agent's whole Response opened by start.
func respondWith(at time.Duration, start *soranav1.ResponseStart, text string) []Step {
	s := respond(at, start.GetResponseId(), text)
	s[0].Msg = &soranav1.AgentMessage{Payload: &soranav1.AgentMessage_ResponseStart{ResponseStart: start}}
	return s
}

// react returns the Agent's request for a Reaction.
func react(at time.Duration, id, kind string, ttl time.Duration) Step {
	return Step{At: at, Msg: &soranav1.AgentMessage{Payload: &soranav1.AgentMessage_ReactionRequest{
		ReactionRequest: &soranav1.ReactionRequest{ReactionId: id, Kind: kind, Intensity: 0.5, TtlMs: uint64(ttl / ms)},
	}}}
}

// toneLibrary returns a Library holding a 200 ms language-neutral asset
// for each kind, each a square wave of its own amplitude.
func toneLibrary(kinds ...string) *reaction.Library {
	l := reaction.NewLibrary()
	for i, k := range kinds {
		pcm := make([]int16, 9600)
		amp := int16(1000 + 500*i)
		for j := range pcm {
			if j/48%2 == 0 {
				pcm[j] = amp
			} else {
				pcm[j] = -amp
			}
		}
		l.Add(k, reaction.Asset{Band: reaction.Mid, PCM: pcm})
	}
	return l
}

// userTurn is one Turn: the user speaks from 500 ms to 1500 ms and the
// turn detector judges it complete.
func userTurn(transcript string, d time.Duration) Scenario {
	var in fake.Fixture
	in.Silence(500 * ms).Speech(1000 * ms).Silence(d - 1500*ms)
	return Scenario{
		Inbound:      in.PCM(),
		EndOfTurn:    []float32{0.90},
		Transcripts:  []string{transcript},
		ASRLatency:   250 * ms,
		AgentLatency: 400 * ms,
		TTS:          shortTTS,
		Duration:     d,
	}
}

// QueueOrder: while the user speaks, the Agent starts a background, a
// normal and a notification Response. The reply to the committed Turn
// goes first, then the notification, the normal and the background one,
// each waiting for the one before.
func QueueOrder() Scenario {
	s := userTurn("hello", 6*time.Second)
	s.Script = append(append(append(
		respondWith(1000*ms, &soranav1.ResponseStart{ResponseId: "b1", Priority: background}, "Later."),
		respondWith(1000*ms, &soranav1.ResponseStart{ResponseId: "n1"}, "News.")...),
		respondWith(1000*ms, &soranav1.ResponseStart{ResponseId: "x1", Priority: notification}, "Alert.")...),
		respondWith(1100*ms, &soranav1.ResponseStart{ResponseId: "n2", Priority: soranav1.ResponsePriority_RESPONSE_PRIORITY_NORMAL}, "More.")...)
	return s
}

// Superseded: while the user's second Turn is open, the Agent starts a
// Response to the first. When the second Turn commits, the late reply is
// superseded; a background Response tied to the first Turn is not, and
// plays after the reply to the second.
func Superseded() Scenario {
	var in fake.Fixture
	in.Silence(500 * ms).Speech(1000 * ms).Silence(2000 * ms).Speech(1000 * ms).Silence(4 * time.Second)
	s := userTurn("", 9*time.Second)
	s.Inbound = in.PCM()
	s.EndOfTurn = []float32{0.90, 0.90}
	s.Transcripts = []string{"one", "two"}
	s.Script = append(
		respondWith(3800*ms, &soranav1.ResponseStart{ResponseId: "late", TurnId: "t1"}, "About one."),
		respondWith(3800*ms, &soranav1.ResponseStart{ResponseId: "bg", TurnId: "t1", Priority: background}, "Also one.")...)
	return s
}

// FloorGap: a notification started while the user speaks, with no reply
// to the user, waits for 1.5 s after the user's last voiced frame.
func FloorGap() Scenario {
	s := userTurn("", 5*time.Second)
	s.Script = respondWith(1000*ms, &soranav1.ResponseStart{ResponseId: "x1", Priority: notification}, "Alert.")
	return s
}

// TTL: a background Response with a 1 s TTL is still waiting for the
// Floor when its TTL ends; it expires unspoken.
func TTL() Scenario {
	s := userTurn("", 4*time.Second)
	s.Script = respondWith(1000*ms, &soranav1.ResponseStart{ResponseId: "b1", Priority: background, TtlMs: 1000}, "Later.")
	return s
}

// PauseCap: the Agent pauses its Response and never resumes it. After
// the 30 s pause cap the engine cancels it, and a Delivery report follows.
func PauseCap() Scenario {
	return Scenario{
		Script: append(respond(200*ms, "r1", weather),
			Step{At: 1000 * ms, Msg: &soranav1.AgentMessage{Payload: &soranav1.AgentMessage_PlaybackPause{PlaybackPause: &soranav1.PlaybackPause{}}}}),
		TTS:      longTTS,
		Duration: 32 * time.Second,
	}
}

// PendingLimit: one Response speaks while the Agent starts nine more; the
// ninth pending one is rejected with a Session error and no state.
func PendingLimit() Scenario {
	script := respond(200*ms, "r1", weather)
	for _, id := range []string{"p1", "p2", "p3", "p4", "p5", "p6", "p7", "p8", "p9"} {
		script = append(script, Step{At: 300 * ms, Msg: &soranav1.AgentMessage{Payload: &soranav1.AgentMessage_ResponseStart{
			ResponseStart: &soranav1.ResponseStart{ResponseId: id},
		}}})
	}
	return Scenario{Script: script, TTS: longTTS, Duration: 1 * time.Second}
}

// ReactionGap: a Reaction requested while the user speaks waits for the
// user's pause, plays at the VAD stop, and the reply follows it.
func ReactionGap() Scenario {
	s := userTurn("hello", 4*time.Second)
	s.Reactions = session.Reactions{Library: toneLibrary("mhm")}
	s.Script = []Step{react(800*ms, "a1", "mhm", 3*time.Second)}
	return s
}

// ReactionTTL: a Reaction whose TTL ends while the user still speaks is
// never played.
func ReactionTTL() Scenario {
	s := userTurn("hello", 4*time.Second)
	s.Reactions = session.Reactions{Library: toneLibrary("mhm")}
	s.Script = []Step{react(800*ms, "a1", "mhm", 500*ms)}
	return s
}

// ReactionCooldown: a second Reaction within the 8 s cooldown of the
// first is dropped.
func ReactionCooldown() Scenario {
	return Scenario{
		Reactions: session.Reactions{Library: toneLibrary("mhm", "laugh")},
		Script:    []Step{react(200*ms, "a1", "laugh", 0), react(1000*ms, "a2", "mhm", 0)},
		Duration:  2 * time.Second,
	}
}

// ReactionUnavailable: a Reaction of a kind with no asset is reported
// unavailable at once.
func ReactionUnavailable() Scenario {
	return Scenario{
		Reactions: session.Reactions{Library: toneLibrary("mhm")},
		Script:    []Step{react(200*ms, "a1", "gasp", 0)},
		Duration:  1 * time.Second,
	}
}

// BackchannelAuto: the Agent opts in to autonomous backchannels. The user
// pauses mid-thought three times, each held by the turn detector. The
// first pause is within 3 s of the Turn's start and is skipped; the
// second plays a backchannel; the third is within its cooldown.
func BackchannelAuto() Scenario {
	var in fake.Fixture
	in.Silence(500 * ms).Speech(1000 * ms).Silence(1000 * ms).Speech(1500 * ms).Silence(1000 * ms).
		Speech(1000 * ms).Silence(1000 * ms).Speech(500 * ms).Silence(3 * time.Second)
	return Scenario{
		Inbound:      in.PCM(),
		EndOfTurn:    []float32{0.20, 0.20, 0.20, 0.90},
		Transcripts:  []string{"so", "i was thinking", "maybe", "tomorrow"},
		ASRLatency:   250 * ms,
		AgentLatency: 400 * ms,
		Script: []Step{{At: 100 * ms, Msg: &soranav1.AgentMessage{Payload: &soranav1.AgentMessage_ReactionPolicy{
			ReactionPolicy: &soranav1.ReactionPolicy{BackchannelKinds: []string{"mhm"}, Intensity: 0.3},
		}}}},
		Reactions: session.Reactions{Library: toneLibrary("mhm")},
		TTS:       shortTTS,
		Duration:  11 * time.Second,
	}
}

// Greeting: with the AI-disclosure greeting configured, the Session plays
// it as it starts; an Agent Response waits for it.
func Greeting() Scenario {
	return Scenario{
		Reactions: session.Reactions{Library: toneLibrary(reaction.NoticeGreeting), Greeting: true},
		Script:    respond(100*ms, "r1", "Hi."),
		TTS:       shortTTS,
		Duration:  1 * time.Second,
	}
}

// Notices: the engine plays the reconnecting and goodbye notices; neither
// is a Reaction, so no reaction.result is sent and the cooldown does not
// apply.
func Notices() Scenario {
	return Scenario{
		Reactions: session.Reactions{Library: toneLibrary(reaction.NoticeReconnecting, reaction.NoticeGoodbye)},
		Notices:   []NoticeStep{{At: 200 * ms, Kind: reaction.NoticeReconnecting}, {At: 600 * ms, Kind: reaction.NoticeGoodbye}},
		Duration:  1500 * ms,
	}
}

// Sorry: synthesis fails, the Response ends as failed and the sorry
// notice plays.
func Sorry() Scenario {
	return Scenario{
		Reactions: session.Reactions{Library: toneLibrary(reaction.NoticeSorry), Sorry: true},
		Script:    respond(200*ms, "r1", "Hello."),
		FailTTS:   true,
		Duration:  1 * time.Second,
	}
}

// MultipartyResume: a second participant joins while a Response speaks.
// The Session suspends: playback holds, the Response pauses and speech in
// the call is not listened to. When the participant leaves the Session
// resumes and the Response completes.
func MultipartyResume() Scenario {
	var in fake.Fixture
	in.Silence(1500 * ms).Speech(700 * ms).Silence(3800 * ms)
	return Scenario{
		Inbound:      in.PCM(),
		Script:       respond(200*ms, "r1", "Hello there. How are you?"),
		Participants: []ParticipantStep{{At: 1000 * ms, Identity: "guest"}, {At: 3000 * ms, Identity: "guest", Left: true}},
		TTS:          longTTS,
		Duration:     6 * time.Second,
	}
}

// MultipartyEnd: a second participant joins while the user speaks; the
// open Turn is dropped and a Response started during the suspension
// waits. The participant stays for 60 s; the Session ends and the waiting
// Response ends with it.
func MultipartyEnd() Scenario {
	var in fake.Fixture
	in.Silence(500 * ms).Speech(1500 * ms).Silence(60 * time.Second)
	return Scenario{
		Inbound:      in.PCM(),
		Transcripts:  []string{"hello"},
		ASRLatency:   250 * ms,
		Script:       respond(1200*ms, "r1", weather),
		Participants: []ParticipantStep{{At: 1000 * ms, Identity: "guest"}},
		TTS:          longTTS,
		Duration:     62 * time.Second,
	}
}

// Acoustic: prosody observations are enabled and announced in
// session.started. Each committed Turn is followed by its
// acoustic.observation; the second is scored against the first.
func Acoustic() Scenario {
	var in fake.Fixture
	in.Silence(500 * ms).Speech(1000 * ms).Silence(2000 * ms).Speech(1000 * ms).Silence(3 * time.Second)
	s := userTurn("", 7*time.Second)
	s.Inbound = in.PCM()
	s.EndOfTurn = []float32{0.90, 0.90}
	s.Transcripts = []string{"one", "two"}
	s.Prosody = true
	return s
}
