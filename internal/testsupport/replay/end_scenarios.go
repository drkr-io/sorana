package replay

import (
	"time"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/session"
	"drkr.io/sorana/internal/session/reaction"
)

// AgentHangup: the Agent sends session.hangup at 2000 ms while a Response
// is speaking. The Session reports ending with reason agent_hangup, the
// Response ends as cancelled with reason hangup and its Delivery report
// follows, and nothing plays after: no goodbye notice.
func AgentHangup() Scenario {
	script := respond(200*ms, "r1", weather)
	script = append(script, Step{At: 2 * time.Second, Msg: &soranav1.AgentMessage{
		Payload: &soranav1.AgentMessage_SessionHangup{SessionHangup: &soranav1.SessionHangup{}},
	}})
	return Scenario{
		Script:   script,
		TTS:      longTTS,
		Duration: 3 * time.Second,
	}
}

// Detach: the Integration detaches the Session at 2000 ms while a
// Response is speaking. The Session reports ending with reason detached,
// then the Response ends as cancelled with reason hangup and its Delivery
// report follows.
func Detach() Scenario {
	return Scenario{
		Script:   respond(200*ms, "r1", weather),
		TTS:      longTTS,
		End:      &EndStep{At: 2 * time.Second, Reason: soranav1.SessionStateReason_SESSION_STATE_REASON_DETACHED},
		Duration: 3 * time.Second,
	}
}

// Shutdown: the daemon shuts down at 2000 ms while a Response is
// speaking. The Response ends as cancelled with reason hangup and its
// Delivery report follows, the 200 ms goodbye notice plays, and only then
// does the Session report ending with reason shutdown and stop.
func Shutdown() Scenario {
	return Scenario{
		Script:    respond(200*ms, "r1", weather),
		TTS:       longTTS,
		Reactions: session.Reactions{Library: toneLibrary(reaction.NoticeGoodbye)},
		Shutdown:  &ShutdownStep{At: 2 * time.Second},
		Duration:  3 * time.Second,
	}
}

// ShutdownLongGoodbye: as Shutdown, but the goodbye notice lasts 8 s. It
// is cut once session.ShutdownGoodbye has passed, at 7000 ms, and the
// Session then reports ending with reason shutdown.
func ShutdownLongGoodbye() Scenario {
	s := Shutdown()
	l := reaction.NewLibrary()
	pcm := make([]int16, 8*48000)
	for i := range pcm {
		if i/48%2 == 0 {
			pcm[i] = 1000
		} else {
			pcm[i] = -1000
		}
	}
	l.Add(reaction.NoticeGoodbye, reaction.Asset{Band: reaction.Mid, PCM: pcm})
	s.Reactions = session.Reactions{Library: l}
	s.Duration = 9 * time.Second
	return s
}
