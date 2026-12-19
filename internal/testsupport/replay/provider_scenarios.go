package replay

import (
	"errors"
	"time"

	"drkr.io/sorana/internal/provider/perr"
	"drkr.io/sorana/internal/session"
	"drkr.io/sorana/internal/session/reaction"
	"drkr.io/sorana/internal/testsupport/fake"
)

// ASRGap: a Turn of two segments whose second fails to transcribe. The
// Turn still commits with the first segment's text and a gap marker,
// after a provider.error naming it.
func ASRGap() Scenario {
	s := Echo()
	s.Transcripts = []string{"book a table", ""}
	s.ASRErrors = []error{nil, &perr.Error{Kind: perr.ASR, Provider: "fake", Class: perr.Transient, Status: 503}}
	return s
}

// ASRDropped: the Turn's only segment is rejected by the ASR. Nothing
// was transcribed, so the Turn is dropped: a provider.error says so and no
// turn.transcript follows.
func ASRDropped() Scenario {
	s := userTurn("", 4*time.Second)
	s.Transcripts = nil
	s.ASRErrors = []error{&perr.Error{Kind: perr.ASR, Provider: "fake", Class: perr.Rejected, Status: 400, Code: "invalid_audio"}}
	return s
}

// ASRExhausted: the first Turn is answered; the second hits the ASR's
// quota. Its Turn is dropped, the Session suspends and the sorry notice
// plays. Later speech is not listened to and a Response the Agent starts
// waits; with no hang-up the Session ends after ASRExhaustedEnd.
func ASRExhausted() Scenario {
	var in fake.Fixture
	in.Silence(500 * ms).Speech(1000 * ms).Silence(2500 * ms).
		Speech(1000 * ms).Silence(2000 * ms).
		Speech(1000 * ms).Silence(10 * time.Second)
	return Scenario{
		Inbound:      in.PCM(),
		EndOfTurn:    []float32{0.90, 0.90, 0.90},
		Transcripts:  []string{"hello", "", "anyone"},
		ASRErrors:    []error{nil, &perr.Error{Kind: perr.ASR, Provider: "fake", Class: perr.RateLimited, Status: 429, Code: "insufficient_quota"}},
		ASRLatency:   250 * ms,
		AgentLatency: 400 * ms,
		Script:       respond(9000*ms, "r1", "Are you there?"),
		Scheduling:   session.Scheduling{ASRExhaustedEnd: 10 * time.Second},
		Reactions:    session.Reactions{Library: toneLibrary(reaction.NoticeSorry)},
		TTS:          shortTTS,
		Duration:     17 * time.Second,
	}
}

// TTSExhausted: the reply to the first Turn hits the TTS quota. It ends
// as failed, the Session becomes listening-only and the sorry notice plays
// once. The user goes on; as no reply was heard the Turn reopens, and is
// still transcribed, but the new reply cannot be spoken: it ends as failed
// at once.
func TTSExhausted() Scenario {
	var in fake.Fixture
	in.Silence(500 * ms).Speech(1000 * ms).Silence(4000 * ms).Speech(1000 * ms).Silence(2500 * ms)
	s := userTurn("", 9*time.Second)
	s.Inbound = in.PCM()
	s.EndOfTurn = []float32{0.90, 0.90}
	s.Transcripts = []string{"one", "two"}
	s.FailTTS = true
	s.TTSError = &perr.Error{Kind: perr.TTS, Provider: "fake", Class: perr.RateLimited, Status: 429,
		Code: "quota_exceeded", Err: errors.New("quota")}
	s.Reactions = session.Reactions{Library: toneLibrary(reaction.NoticeSorry), Sorry: true}
	return s
}
