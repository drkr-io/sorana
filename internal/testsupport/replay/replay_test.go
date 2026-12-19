package replay

import (
	"flag"
	"os"
	"strconv"
	"strings"
	"testing"

	"go.uber.org/goleak"
)

var update = flag.Bool("update", false, "rewrite testdata/*.log")

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

// rules lists, per scenario, the log lines its turn-taking rule requires,
// in order, and lines it must not contain. They hold independently of the
// reviewed golden logs.
var rules = map[string]struct{ want, absent []string }{
	"echo": {want: []string{
		"520ms -> seq=2 session=s1 turn.started turn=t1",
		"2000ms turn t1 vad stop, end of turn 0.30: hesitation hold",
		"2420ms turn t1 resumed, hesitation hold cancelled",
		"3850ms turn t1 committed",
	}},
	// Speech ends at 1500 ms: VAD stop 300 ms later, commit once the
	// transcript is in.
	"commit": {want: []string{
		"1800ms turn t1 vad stop, end of turn 0.90: endpointed",
		"2050ms turn t1 committed",
	}},
	// 2.0 s of silence after speech ends at 1500 ms.
	"hesitation": {want: []string{
		"1800ms turn t1 vad stop, end of turn 0.20: hesitation hold",
		"3500ms turn t1 hesitation timeout: endpointed",
		"3500ms turn t1 committed",
	}},
	"hint": {
		want: []string{
			"2050ms turn t1 provider endpoint hint ignored",
			"3000ms turn t1 vad stop, no turn detector: hesitation hold",
			"3250ms turn t1 provider endpoint hint: endpointed",
			`3250ms -> seq=3 session=s1 turn.transcript turn=t1 revision=1 committed=true participant=caller text="book a table for two"`,
		},
		absent: []string{"hesitation timeout"},
	},
	"language": {want: []string{
		"1600ms turn t1 vad stop, end of turn 0.90: endpointed",
		"language sk detected, turn detector off",
		"turn t2 vad stop, language sk not allow-listed: hesitation hold",
		"6300ms turn t2 hesitation timeout: endpointed",
		"language set to en-GB, turn detector on",
		"9400ms turn t3 vad stop, end of turn 0.90: endpointed",
	}},
	"reopen": {
		want: []string{
			"turn.transcript turn=t1 revision=1 committed=true",
			"turn.reopened turn=t1 revision=1",
			"response=echo-t1 state=RESPONSE_STATE_KIND_EXPIRED reason=RESPONSE_END_REASON_SUPERSEDED",
			"turn t1 vad stop, reopened: hesitation hold",
			`turn.transcript turn=t1 revision=2 committed=true participant=caller text="book a table for two"`,
			"turn.started turn=t2",
			"response=echo-t1.2 state=RESPONSE_STATE_KIND_INTERRUPTED reason=RESPONSE_END_REASON_INTERRUPTED interrupting_turn=t2",
			"response=echo-t2 state=RESPONSE_STATE_KIND_COMPLETED",
		},
		absent: []string{"echo-t1 state=RESPONSE_STATE_KIND_SPEAKING", "turn.reopened turn=t2"},
	},
	"hold": {want: []string{
		"100ms turn hold started",
		"2050ms turn t1 commit deferred by hold",
		"3650ms turn t1 commit deferred by hold",
		"3800ms turn hold ended: released",
		`3800ms -> seq=3 session=s1 turn.transcript turn=t1 revision=1 committed=true participant=caller text="wait let me think"`,
		"7850ms turn t2 commit deferred by hold",
		"10000ms turn hold ended: cap reached",
		"10000ms turn t2 committed",
	}},
	// "mhm" at 2700 ms (first frame 2720 ms) and 3400 ms: 2.0 s after the
	// second onset the reply resumes; its 69 frames play in two runs.
	"backchannel": {
		want: []string{
			"2720ms -> seq=6 session=s1 response.state response=echo-t1 state=RESPONSE_STATE_KIND_PAUSED",
			"user backchannel during playback (1 so far)",
			"user backchannel during playback (2 so far)",
			"5420ms false interruption: response echo-t1 resumes, generation 1",
			"5420ms -> seq=7 session=s1 response.state response=echo-t1 state=RESPONSE_STATE_KIND_SPEAKING",
			"response=echo-t1 state=RESPONSE_STATE_KIND_COMPLETED",
			"audio 2600ms..2740ms frames=7",
			"audio 5420ms..6660ms frames=62",
		},
		absent: []string{"turn t2", "transcription failed", "delivery.report", "dropped"},
	},
	// The user speaks from 3000 ms: playback pauses at the first speech
	// frame, and the Turn starts once speech exceeds 500 ms, not at onset.
	// 22 frames (440 ms) were published; less the 200 ms playout allowance,
	// 240 ms of the 1380 ms reply was heard: 4 of 23 code points, rounded
	// down to no whole word.
	"interruption": {want: []string{
		"3020ms -> seq=6 session=s1 response.state response=echo-t1 state=RESPONSE_STATE_KIND_PAUSED",
		"3520ms -> seq=7 session=s1 turn.started turn=t2",
		"3520ms -> seq=8 session=s1 response.state response=echo-t1 state=RESPONSE_STATE_KIND_INTERRUPTED reason=RESPONSE_END_REASON_INTERRUPTED interrupting_turn=t2",
		`3520ms -> seq=9 session=s1 delivery.report response=echo-t1 generated=23 submitted=23 synthesised=23 published=5 heard=0 heard_ms=240 confidence=HEARD_CONFIDENCE_INTERPOLATED heard_prefix="" unheard="hello there how are you"`,
		`turn.transcript turn=t2 revision=1 committed=true participant=caller text="stop"`,
		"audio 2600ms..3040ms",
	}},
	// r1 publishes from 350 ms and pauses at the first speech frame,
	// 2020 ms: 84 frames, 1680 ms. Heard: 1680 − 100/2 − 200 = 1430 ms of
	// the first Segment's 1470 ms (49 spoken code points at 30 ms) over its
	// original 50 code points: 24.3, which ends "weather". Published:
	// 28.6, rounded down to the same word.
	"bargein": {
		want: []string{
			"2020ms -> seq=4 session=s1 response.state response=r1 state=RESPONSE_STATE_KIND_PAUSED",
			"2520ms -> seq=5 session=s1 turn.started turn=t1",
			"2520ms -> seq=6 session=s1 response.state response=r1 state=RESPONSE_STATE_KIND_INTERRUPTED reason=RESPONSE_END_REASON_INTERRUPTED interrupting_turn=t1",
			`2520ms -> seq=7 session=s1 delivery.report response=r1 generated=77 submitted=77 synthesised=50 published=24 heard=24 heard_ms=1430 confidence=HEARD_CONFIDENCE_INTERPOLATED heard_prefix="Hello there. The weather" unheard=" today is sunny and warm. Tomorrow brings light rain."`,
			"response=echo-t1 state=RESPONSE_STATE_KIND_COMPLETED",
			"audio 350ms..2030ms frames=84",
			"audio 4300ms",
		},
		absent: []string{"response r1 published 81600 samples"},
	},
	// Heard 1680 − 200 = 1480 ms; "weather" ends at 24 spoken code points,
	// 1440 ms, and "today" at 30, 1800 ms.
	"timestamps": {want: []string{
		`2520ms -> seq=7 session=s1 delivery.report response=r1 generated=77 submitted=77 synthesised=50 published=24 heard=24 heard_ms=1480 confidence=HEARD_CONFIDENCE_TIMESTAMPED heard_prefix="Hello there. The weather"`,
	}},
	// Speech during playback from 3000 ms (first frame 3020 ms): the second
	// word is due after 300 ms of audio, plus 50 ms ASR latency.
	"words": {
		want: []string{
			"3020ms -> seq=6 session=s1 response.state response=echo-t1 state=RESPONSE_STATE_KIND_PAUSED",
			"3350ms speech during playback reached 2 words: interruption final",
			"3350ms -> seq=7 session=s1 turn.started turn=t2",
			"3350ms -> seq=8 session=s1 response.state response=echo-t1 state=RESPONSE_STATE_KIND_INTERRUPTED reason=RESPONSE_END_REASON_INTERRUPTED interrupting_turn=t2",
			`delivery.report response=echo-t1 generated=23 submitted=23 synthesised=23 published=5 heard=5 heard_ms=440 confidence=HEARD_CONFIDENCE_INTERPOLATED heard_prefix="hello"`,
			`turn.transcript turn=t2 revision=1 committed=true participant=caller text="wait stop"`,
		},
		absent: []string{"reached 1 words"},
	},
	// A 300 ms cough at 2000 ms: paused at 2020 ms, resumed 2.0 s later
	// under generation 1, and all 228 frames (76 spoken code points × 3)
	// play in two runs.
	"false_interruption": {
		want: []string{
			"2020ms speech during playback: response r1 ducked and paused, generation 1",
			"2020ms -> seq=4 session=s1 response.state response=r1 state=RESPONSE_STATE_KIND_PAUSED",
			"user backchannel during playback (1 so far)",
			"4020ms false interruption: response r1 resumes, generation 1",
			"4020ms -> seq=5 session=s1 response.state response=r1 state=RESPONSE_STATE_KIND_SPEAKING",
			"-> seq=6 session=s1 response.state response=r1 state=RESPONSE_STATE_KIND_COMPLETED",
			"audio 350ms..2030ms frames=84",
			"audio 4020ms..6900ms frames=144",
		},
		absent: []string{"turn t1", "delivery.report", "generation 2", "dropped"},
	},
	// Cancelled at 1500 ms after 58 frames; the late chunks that keep
	// arriving every 300 ms are dropped, and r2's audio is the only audio
	// after the flush. r1's first Segment is still arriving, so heard text
	// is interpolated at the assumed slow rate: 960 ms of 50 code points at
	// 100 ms each is 9.6, which ends "Hello".
	"flush": {
		want: []string{
			"1500ms -> seq=4 session=s1 response.state response=r1 state=RESPONSE_STATE_KIND_CANCELLED reason=RESPONSE_END_REASON_AGENT_CANCEL",
			`1500ms -> seq=5 session=s1 delivery.report response=r1 generated=77 submitted=77 synthesised=0 published=5 heard=5 heard_ms=960 confidence=HEARD_CONFIDENCE_INTERPOLATED heard_prefix="Hello"`,
			"1650ms speaker dropped 25 stale frames",
			"1930ms speaker dropped 22 stale frames",
			"response=r2 state=RESPONSE_STATE_KIND_COMPLETED",
			"audio 350ms..1510ms frames=58",
			"audio 1650ms..2430ms frames=39",
		},
	},
	// Paused for a second under the same Generation; 33 + 50 frames
	// published before the stop.
	"pause": {
		want: []string{
			"1000ms -> seq=4 session=s1 response.state response=r1 state=RESPONSE_STATE_KIND_PAUSED",
			"2000ms -> seq=5 session=s1 response.state response=r1 state=RESPONSE_STATE_KIND_SPEAKING",
			"3000ms -> seq=6 session=s1 response.state response=r1 state=RESPONSE_STATE_KIND_CANCELLED reason=RESPONSE_END_REASON_AGENT_CANCEL",
			`3000ms -> seq=7 session=s1 delivery.report response=r1 generated=77 submitted=77 synthesised=50 published=24 heard=24 heard_ms=1460`,
			"audio 350ms..1010ms frames=33",
			"audio 2000ms..3000ms frames=50",
		},
		absent: []string{"generation 2"},
	},
	"expressions": {
		want: []string{
			"response r1 expressions dropped: 1 (1 this session)",
			"response r1 expressions dropped: 1 (2 this session)",
			"response=r1 state=RESPONSE_STATE_KIND_COMPLETED",
			"audio 350ms..1090ms frames=37",
		},
		absent: []string{"delivery.report"},
	},
	// The Session ends at 2000 ms; the last reported position is 80
	// frames, 1600 ms: heard 1400 ms, 14 of 50 code points at the slow
	// rate, which ends "there.".
	"hangup": {want: []string{
		"2000ms -> seq=4 session=s1 response.state response=r1 state=RESPONSE_STATE_KIND_CANCELLED reason=RESPONSE_END_REASON_HANGUP",
		`2000ms -> seq=5 session=s1 delivery.report response=r1 generated=77 submitted=77 synthesised=0 published=16 heard=12 heard_ms=1400 confidence=HEARD_CONFIDENCE_INTERPOLATED heard_prefix="Hello there."`,
	}},
	// Reply first, then notification, normal and background; the
	// non-replies wait for 1.5 s after the user's last voiced frame.
	"queue_order": {want: []string{
		"2050ms floor gap: next response waits 950ms",
		"2450ms response echo-t1 synthesis opened, generation 1",
		"3000ms response x1 synthesis opened, generation 2",
		"response n1 synthesis opened, generation 3",
		"response n2 synthesis opened, generation 4",
		"response b1 synthesis opened, generation 5",
	}},
	"superseded": {
		want: []string{
			"5050ms -> seq=11 session=s1 response.state response=late state=RESPONSE_STATE_KIND_EXPIRED reason=RESPONSE_END_REASON_SUPERSEDED",
			"response echo-t2 synthesis opened",
			"response=bg state=RESPONSE_STATE_KIND_COMPLETED",
		},
		absent: []string{"response late synthesis opened", "response=bg state=RESPONSE_STATE_KIND_EXPIRED"},
	},
	"floor_gap": {want: []string{
		"2050ms floor gap: next response waits 950ms",
		"3000ms response x1 synthesis opened, generation 1",
	}},
	"ttl": {
		want:   []string{"2000ms -> seq=4 session=s1 response.state response=b1 state=RESPONSE_STATE_KIND_EXPIRED reason=RESPONSE_END_REASON_TTL"},
		absent: []string{"response b1 synthesis opened"},
	},
	"pause_cap": {want: []string{
		"1000ms -> seq=4 session=s1 response.state response=r1 state=RESPONSE_STATE_KIND_PAUSED",
		"31000ms -> seq=5 session=s1 response.state response=r1 state=RESPONSE_STATE_KIND_CANCELLED reason=RESPONSE_END_REASON_PAUSE_CAP",
		"31000ms -> seq=6 session=s1 delivery.report response=r1",
	}},
	"pending_limit": {
		want: []string{
			"300ms -> seq=10 session=s1 response.state response=p8 state=RESPONSE_STATE_KIND_PENDING",
			"300ms -> seq=11 session=s1 session.error code=SESSION_ERROR_CODE_PENDING_LIMIT ref=p9",
		},
		absent: []string{"response=p9"},
	},
	"reaction_gap": {want: []string{
		"800ms reaction a1 requested: mhm",
		"1800ms reaction a1 playing mhm, generation 1",
		"1800ms -> seq=3 session=s1 reaction.result reaction=a1 outcome=REACTION_OUTCOME_PLAYED",
		"audio 1800ms..2000ms frames=10",
	}},
	"reaction_ttl": {
		want:   []string{"1300ms -> seq=3 session=s1 reaction.result reaction=a1 outcome=REACTION_OUTCOME_TTL"},
		absent: []string{"playing mhm"},
	},
	"reaction_cooldown": {
		want: []string{
			"200ms -> seq=2 session=s1 reaction.result reaction=a1 outcome=REACTION_OUTCOME_PLAYED",
			"1000ms -> seq=3 session=s1 reaction.result reaction=a2 outcome=REACTION_OUTCOME_COOLDOWN",
		},
		absent: []string{"playing mhm"},
	},
	"reaction_unavailable": {want: []string{
		"200ms -> seq=2 session=s1 reaction.result reaction=a1 outcome=REACTION_OUTCOME_UNAVAILABLE",
	}},
	"backchannel_auto": {
		want: []string{
			"2100ms backchannel skipped: turn t1 started under 3000ms ago",
			"4600ms backchannel mhm playing, generation 1",
			"6600ms backchannel skipped: cooldown",
			"8050ms turn t1 committed",
		},
		absent: []string{"reaction.result"},
	},
	"greeting": {want: []string{
		"0ms notice notice.greeting playing, generation 1",
		"audio 0ms..200ms frames=10",
		"audio 250ms..",
	}},
	"notices": {
		want: []string{
			"200ms notice notice.reconnecting playing, generation 1",
			"600ms notice notice.goodbye playing, generation 2",
		},
		absent: []string{"reaction.result"},
	},
	"sorry": {want: []string{
		"300ms -> seq=3 session=s1 provider.error kind=PROVIDER_KIND_TTS provider=fake class=PROVIDER_ERROR_CLASS_TRANSIENT ref=r1",
		"300ms -> seq=4 session=s1 response.state response=r1 state=RESPONSE_STATE_KIND_CANCELLED reason=RESPONSE_END_REASON_FAILED",
		"300ms notice notice.sorry playing",
		"audio 300ms..500ms frames=10",
	}},
	"multiparty_resume": {
		want: []string{
			"1000ms -> seq=4 session=s1 participant.joined participant=guest",
			"1000ms -> seq=5 session=s1 session.state state=SESSION_STATE_KIND_SUSPENDED reason=SESSION_STATE_REASON_MULTIPARTY",
			"1000ms -> seq=6 session=s1 response.state response=r1 state=RESPONSE_STATE_KIND_PAUSED",
			"3000ms -> seq=7 session=s1 participant.left participant=guest",
			"3000ms -> seq=8 session=s1 session.state state=SESSION_STATE_KIND_ACTIVE reason=SESSION_STATE_REASON_ONE_TO_ONE",
			"3000ms -> seq=9 session=s1 response.state response=r1 state=RESPONSE_STATE_KIND_SPEAKING",
			"response=r1 state=RESPONSE_STATE_KIND_COMPLETED",
			"audio 350ms..1010ms",
			"audio 3000ms..",
		},
		absent: []string{"turn.started"},
	},
	"multiparty_end": {
		want: []string{
			"1000ms turn t1 dropped",
			"61000ms -> seq=6 session=s1 session.state state=SESSION_STATE_KIND_ENDING reason=SESSION_STATE_REASON_MULTIPARTY_TIMEOUT",
			"61000ms -> seq=7 session=s1 response.state response=r1 state=RESPONSE_STATE_KIND_CANCELLED reason=RESPONSE_END_REASON_HANGUP",
		},
		absent: []string{"turn.transcript", "synthesis opened"},
	},
	"acoustic": {want: []string{
		"session.started participants=[caller] language=en acoustic_observation=true",
		"2050ms -> seq=3 session=s1 turn.transcript turn=t1",
		"2050ms -> seq=4 session=s1 acoustic.observation turn=t1 revision=1 baseline_turns=0 speech_ms=1000",
		"5050ms -> seq=10 session=s1 acoustic.observation turn=t2 revision=1 baseline_turns=1",
	}},
	"asr_gap": {want: []string{
		"2250ms turn t1 segment 0 transcribed",
		"3850ms turn t1 segment 1 transcription failed",
		"3850ms -> seq=3 session=s1 provider.error kind=PROVIDER_KIND_ASR provider=fake class=PROVIDER_ERROR_CLASS_TRANSIENT ref=t1 status=503 code= turn_dropped=false",
		`3850ms -> seq=4 session=s1 turn.transcript turn=t1 revision=1 committed=true participant=caller text="book a table" gap=true`,
		"response=echo-t1 state=RESPONSE_STATE_KIND_COMPLETED",
	}},
	"asr_dropped": {
		want: []string{
			"2050ms turn t1 dropped: nothing transcribed",
			"2050ms -> seq=3 session=s1 provider.error kind=PROVIDER_KIND_ASR provider=fake class=PROVIDER_ERROR_CLASS_REJECTED ref=t1 status=400 code=invalid_audio turn_dropped=true",
		},
		absent: []string{"turn.transcript", "response.state"},
	},
	"asr_exhausted": {
		want: []string{
			"response=echo-t1 state=RESPONSE_STATE_KIND_COMPLETED",
			"5550ms -> seq=8 session=s1 provider.error kind=PROVIDER_KIND_ASR provider=fake class=PROVIDER_ERROR_CLASS_RATE_LIMITED ref=t2 status=429 code=insufficient_quota turn_dropped=true",
			"5550ms -> seq=9 session=s1 session.state state=SESSION_STATE_KIND_SUSPENDED reason=SESSION_STATE_REASON_ASR_EXHAUSTED",
			"5550ms notice notice.sorry playing",
			"9000ms -> seq=10 session=s1 response.state response=r1 state=RESPONSE_STATE_KIND_PENDING",
			"15550ms -> seq=11 session=s1 session.state state=SESSION_STATE_KIND_ENDING reason=SESSION_STATE_REASON_ASR_EXHAUSTED_TIMEOUT",
			"15550ms -> seq=12 session=s1 response.state response=r1 state=RESPONSE_STATE_KIND_CANCELLED",
			"audio 5550ms..5750ms frames=10",
		},
		absent: []string{"turn t3", "turn.transcript turn=t2", "response=r1 state=RESPONSE_STATE_KIND_SPEAKING"},
	},
	"tts_exhausted": {
		want: []string{
			"2550ms -> seq=5 session=s1 provider.error kind=PROVIDER_KIND_TTS provider=fake class=PROVIDER_ERROR_CLASS_RATE_LIMITED ref=echo-t1 status=429 code=quota_exceeded",
			"2550ms -> seq=6 session=s1 response.state response=echo-t1 state=RESPONSE_STATE_KIND_CANCELLED reason=RESPONSE_END_REASON_FAILED",
			"2550ms -> seq=7 session=s1 session.state state=SESSION_STATE_KIND_LISTENING_ONLY reason=SESSION_STATE_REASON_TTS_EXHAUSTED",
			"2550ms notice notice.sorry playing",
			`turn.transcript turn=t1 revision=2 committed=true participant=caller text="one two"`,
			"response=echo-t1.2 state=RESPONSE_STATE_KIND_CANCELLED reason=RESPONSE_END_REASON_FAILED",
		},
		absent: []string{"state=RESPONSE_STATE_KIND_SPEAKING", "synthesis opened, generation 2"},
	},
	// Segment 0 (1500 ms) fails with a 503 and is sent again: one retry,
	// one error, 1500 ms duplicated; segment 1 is 1200 ms. 4200 ms at
	// 0.006 EUR a minute, 23 code points at 15 EUR a million, and 1,000
	// input plus 70 output tokens at 3 and 15 EUR a million.
	"usage_retry": {want: []string{
		"5000ms usage report model=m1 input=600 output=50",
		"60000ms -> seq=7 session=s1 usage.summary final=false elapsed_ms=60000 " +
			"[asr/fake requests=2 retries=1 errors=1 audio_ms=4200 duplicate_audio_ms=1500 characters=0 duplicate_characters=0 synthesized_ms=0 cancelled=0 discarded_ms=0 estimate=0.000420EUR] " +
			"[tts/fake requests=1 retries=0 errors=0 audio_ms=0 duplicate_audio_ms=0 characters=23 duplicate_characters=0 synthesized_ms=1380 cancelled=0 discarded_ms=0 estimate=0.000345EUR] " +
			"[agent/m1 reports=2 input=1000 output=70 cache_read=200 cache_write=0 estimate=0.004050EUR] " +
			"[budget session asr/fake audio_ms used=4200.000000 limit=600000.000000 enforced=true exceeded=false] " +
			"[budget session agent/m1 tokens used=1070.000000 limit=1000.000000 enforced=false exceeded=true] estimate=0.004815EUR",
		"61000ms -> seq=8 session=s1 usage.summary final=true elapsed_ms=61000 [asr/fake requests=2 retries=1",
	}},
	// r1 received 3940 ms of audio (its first Segment's 2940 ms and 1000
	// ms of the second) and published 1680 ms before the interruption:
	// 2260 ms discarded, and its unfinished synthesis cancelled.
	"usage_discarded": {want: []string{
		"2520ms -> seq=7 session=s1 delivery.report response=r1",
		"7000ms -> seq=12 session=s1 usage.summary final=true elapsed_ms=7000 " +
			"[asr/fake requests=1 retries=0 errors=0 audio_ms=1500 duplicate_audio_ms=0 characters=0 duplicate_characters=0 synthesized_ms=0 cancelled=0 discarded_ms=0 estimate=0.000150EUR] " +
			"[tts/fake requests=3 retries=0 errors=0 audio_ms=0 duplicate_audio_ms=0 characters=80 duplicate_characters=0 synthesized_ms=4180 cancelled=1 discarded_ms=2260 estimate=0.001200EUR]",
	}},
	// Segment 0 (700 ms of speech and the 300 ms VAD stop) was
	// transcribed, then its Turn was dropped: 1000 ms discarded.
	"usage_asr_discarded": {want: []string{
		"1750ms turn t1 segment 0 transcribed",
		"2000ms turn t1 dropped",
		`4050ms -> seq=8 session=s1 turn.transcript turn=t2 revision=1 committed=true participant=caller text="again"`,
		"[asr/fake requests=2 retries=0 errors=0 audio_ms=2300 duplicate_audio_ms=0 characters=0 duplicate_characters=0 synthesized_ms=0 cancelled=0 discarded_ms=1000 ",
	}},
	// "one" spends the three-character Session budget; the next reply is
	// never sent to the TTS.
	"usage_session_budget": {
		want: []string{
			"2640ms -> seq=6 session=s1 response.state response=echo-t1 state=RESPONSE_STATE_KIND_COMPLETED",
			"7450ms -> seq=10 session=s1 provider.error kind=PROVIDER_KIND_TTS provider=fake class=PROVIDER_ERROR_CLASS_EXHAUSTED ref=echo-t2",
			"7450ms -> seq=12 session=s1 session.state state=SESSION_STATE_KIND_LISTENING_ONLY reason=SESSION_STATE_REASON_TTS_EXHAUSTED",
			"[tts/fake requests=1 retries=0 errors=0 audio_ms=0 duplicate_audio_ms=0 characters=3 ",
			"[budget session tts/fake characters used=3.000000 limit=3.000000 enforced=true exceeded=true]",
		},
		absent: []string{"echo-t2 synthesis opened", "final=false"},
	},
	// session.hangup at 2000 ms ends the Session at once: ending first,
	// then the speaking Response cancelled with reason hangup and its
	// Delivery report; no goodbye notice.
	"agent_hangup": {
		want: []string{
			"2000ms -> seq=4 session=s1 session.state state=SESSION_STATE_KIND_ENDING reason=SESSION_STATE_REASON_AGENT_HANGUP",
			"2000ms -> seq=5 session=s1 response.state response=r1 state=RESPONSE_STATE_KIND_CANCELLED reason=RESPONSE_END_REASON_HANGUP",
			"2000ms -> seq=6 session=s1 delivery.report response=r1",
		},
		absent: []string{"notice"},
	},
	// Detach at 2000 ms: the same orderly end, with reason detached.
	"detach": {
		want: []string{
			"2000ms -> seq=4 session=s1 session.state state=SESSION_STATE_KIND_ENDING reason=SESSION_STATE_REASON_DETACHED",
			"2000ms -> seq=5 session=s1 response.state response=r1 state=RESPONSE_STATE_KIND_CANCELLED reason=RESPONSE_END_REASON_HANGUP",
			"2000ms -> seq=6 session=s1 delivery.report response=r1",
		},
		absent: []string{"notice"},
	},
	// Shutdown at 2000 ms: the speaking Response is cancelled with
	// reason hangup and its Delivery report follows, the 200 ms goodbye
	// plays, and only then ending with reason shutdown.
	"shutdown": {
		want: []string{
			"2000ms session ending: daemon shutting down",
			"2000ms -> seq=4 session=s1 response.state response=r1 state=RESPONSE_STATE_KIND_CANCELLED reason=RESPONSE_END_REASON_HANGUP",
			"2000ms notice notice.goodbye playing",
			"2000ms -> seq=5 session=s1 delivery.report response=r1",
			"notice notice.goodbye finished",
			"-> seq=6 session=s1 session.state state=SESSION_STATE_KIND_ENDING reason=SESSION_STATE_REASON_SHUTDOWN",
			"goodbye done: session ended",
		},
		absent: []string{"seq=7"},
	},
	// An 8 s goodbye is cut 5 s after the shutdown, at 7000 ms.
	"shutdown_long_goodbye": {
		want: []string{
			"2000ms -> seq=4 session=s1 response.state response=r1 state=RESPONSE_STATE_KIND_CANCELLED reason=RESPONSE_END_REASON_HANGUP",
			"2000ms notice notice.goodbye playing",
			"2000ms -> seq=5 session=s1 delivery.report response=r1",
			"7000ms goodbye cut at 5000ms",
			"7000ms -> seq=6 session=s1 session.state state=SESSION_STATE_KIND_ENDING reason=SESSION_STATE_REASON_SHUTDOWN",
		},
		absent: []string{"seq=7"},
	},
	// The Draft goes out when the hesitating Turn's transcript is in; its
	// Response is held and pre-synthesised, and plays at the commit that
	// confirms it, with no second dispatch.
	"draft_confirmed": {
		want: []string{
			"speculation=true",
			"2050ms -> seq=3 session=s1 turn.draft turn=t1 revision=1",
			"2450ms response draft-t1.1 held for turn t1 draft revision 1",
			"2450ms response draft-t1.1 pre-synthesis of its first segment opened",
			"3500ms -> seq=5 session=s1 turn.transcript turn=t1 revision=2 committed=true",
			"confirmed_draft_revision=1",
			"3500ms -> seq=6 session=s1 response.state response=draft-t1.1 state=RESPONSE_STATE_KIND_SPEAKING",
			"[speculation offered=1 confirmed=1 discarded=0]",
		},
		absent: []string{"echo-t1", "synthesis opened"},
	},
	// Later speech discards the Draft: the held Response ends with
	// draft_mismatch, its pre-synthesised audio is discarded TTS work, and
	// the whole Turn is answered after the commit.
	"draft_discarded": {
		want: []string{
			"2050ms -> seq=3 session=s1 turn.draft turn=t1 revision=1",
			"3550ms turn t1 draft revision 1 discarded: later speech",
			"3550ms -> seq=5 session=s1 response.state response=draft-t1.1 state=RESPONSE_STATE_KIND_CANCELLED reason=RESPONSE_END_REASON_DRAFT_MISMATCH",
			"3550ms -> seq=6 session=s1 turn.transcript turn=t1 revision=2 committed=true participant=caller text=\"book a table for two\"\n",
			"3950ms response echo-t1.2 started",
			"discarded_ms=240",
			"[speculation offered=1 confirmed=0 discarded=1]",
		},
		absent: []string{"confirmed_draft_revision", "draft-t1.1 state=RESPONSE_STATE_KIND_SPEAKING"},
	},
	// One Draft per Session: the second Turn finds speculation off.
	"draft_budget": {
		want: []string{
			"turn.draft turn=t1 revision=1",
			"confirmed_draft_revision=1",
			"6550ms speculation off for the session: max_drafts reached",
			"8000ms -> seq=9 session=s1 turn.transcript turn=t2 revision=1 committed=true",
			"8400ms response echo-t2 started",
			"[budget session speculation drafts used=1.000000 limit=1.000000 enforced=true exceeded=true]",
		},
		absent: []string{"turn.draft turn=t2"},
	},
	// The per-day cap is spent: no Draft, a normal reply.
	"draft_day_cap": {
		want: []string{
			"2050ms turn t1 draft skipped: daily draft cap reached",
			"3500ms -> seq=3 session=s1 turn.transcript turn=t1 revision=1 committed=true",
			"3900ms response echo-t1 started",
		},
		absent: []string{"turn.draft", "[speculation"},
	},
	// Shadow mode leaves no trace in the event log.
	"shadow_speculation": {
		want: []string{
			"3500ms -> seq=3 session=s1 turn.transcript turn=t1 revision=1 committed=true",
			"7850ms -> seq=8 session=s1 turn.transcript turn=t2 revision=1 committed=true",
		},
		absent: []string{"draft", "speculation"},
	},
}

// TestScenarios checks every scenario's turn-taking rule and its reviewed
// log in testdata/<name>.log.
func TestScenarios(t *testing.T) {
	for _, sc := range Scenarios() {
		t.Run(sc.Name, func(t *testing.T) {
			got, err := Run(sc.New())
			if err != nil {
				t.Fatal(err)
			}
			r, ok := rules[sc.Name]
			if !ok {
				t.Fatalf("no rules for scenario %q", sc.Name)
			}
			rest := got
			for _, w := range r.want {
				i := strings.Index(rest, w)
				if i < 0 {
					t.Fatalf("log lacks %q after the previous rule line:\n%s", w, got)
				}
				rest = rest[i+len(w):]
			}
			for _, a := range r.absent {
				if strings.Contains(got, a) {
					t.Fatalf("log contains %q:\n%s", a, got)
				}
			}
			golden := "testdata/" + sc.Name + ".log"
			if *update {
				if err := os.WriteFile(golden, []byte(got), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(golden)
			if err != nil {
				t.Fatal(err)
			}
			if got != string(want) {
				t.Fatalf("event log differs from %s (run with -update to accept):\n%s", golden, firstDiff(string(want), got))
			}
		})
	}
}

// TestDeterminism replays every scenario SORANA_REPLAY_RUNS times (default
// 50) and requires byte-identical logs. CI runs 1,000 under -race.
func TestDeterminism(t *testing.T) {
	runs := 50
	if v := os.Getenv("SORANA_REPLAY_RUNS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			t.Fatalf("SORANA_REPLAY_RUNS=%q: want a positive integer", v)
		}
		runs = n
	}
	for _, sc := range Scenarios() {
		t.Run(sc.Name, func(t *testing.T) {
			first, err := Run(sc.New())
			if err != nil {
				t.Fatal(err)
			}
			for i := 1; i < runs; i++ {
				got, err := Run(sc.New())
				if err != nil {
					t.Fatalf("run %d: %v", i, err)
				}
				if got != first {
					t.Fatalf("run %d diverged from run 0:\n%s", i, firstDiff(first, got))
				}
			}
			t.Logf("%d replays, identical logs", runs)
		})
	}
}

func firstDiff(want, got string) string {
	w, g := strings.Split(want, "\n"), strings.Split(got, "\n")
	for i := range max(len(w), len(g)) {
		var wl, gl string
		if i < len(w) {
			wl = w[i]
		}
		if i < len(g) {
			gl = g[i]
		}
		if wl != gl {
			return "line " + strconv.Itoa(i+1) + ":\n  want: " + wl + "\n  got:  " + gl
		}
	}
	return "(no difference)"
}
