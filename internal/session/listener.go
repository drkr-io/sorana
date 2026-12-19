package session

import (
	"sync/atomic"
	"time"

	"drkr.io/sorana/audio"
	"drkr.io/sorana/internal/clock"
	"drkr.io/sorana/internal/inbox"
	"drkr.io/sorana/internal/prosody"
	"drkr.io/sorana/provider"
)

const (
	// maxTurnSamples bounds the audio the turn detector scores: the last
	// 8 s of the Turn.
	maxTurnSamples = 8 * audio.InRate
	// speechThreshold is the VAD probability that counts as speech.
	speechThreshold = 0.5
)

// listenerCmd is a controller command to the listener.
type listenerCmd uint8

const (
	// cmdFrame: the event is an inbound frame, not a command.
	cmdFrame listenerCmd = iota
	// cmdTurnEnded: a Turn committed; arg is its last segment.
	cmdTurnEnded
	// cmdAssistant: arg 1 while the assistant is publishing audio, else 0.
	cmdAssistant
	// cmdScoring: arg 1 when VAD stops are scored by the turn detector.
	cmdScoring
	// cmdConfirm: the streaming ASR heard enough words in the gated
	// speech; the interruption is final.
	cmdConfirm
	// cmdReopen: the last committed Turn reopened.
	cmdReopen
	// cmdSuspend: arg 1 while the Session is suspended: inbound audio is
	// dropped and the open Turn's audio discarded; 0 resumes.
	cmdSuspend
	// cmdGap: the listener's frame-gap timer fired.
	cmdGap
)

// listenerEvent is an inbound frame or a controller command; one struct so
// per-frame posts do not box.
type listenerEvent struct {
	frame audio.Frame
	cmd   listenerCmd
	arg   int
}

// stopMark is where a segment's VAD stop fell in the Turn audio.
type stopMark struct {
	segment int
	at      int64
}

// listener turns inbound frames into coarse controller events: speech
// onset, a VAD stop scored by the turn detector, and user backchannels. It
// posts at most one controller event per frame or command.
//
// While the assistant is publishing, speech is gated: at its onset the
// listener ducks playback and tells the controller, but the speech starts
// no Turn until it outlasts the final-interruption threshold, or the
// controller confirms it on a streaming ASR's word count. Gated speech
// reaches ASR only when the ASR sends partials. Gated speech that stops
// sooner is a user backchannel and is discarded.
type listener struct {
	in   *inbox.Inbox[listenerEvent]
	ctl  *inbox.Inbox[any]
	vad  provider.VAD
	turn provider.TurnDetector // nil: no turn detector
	asr  provider.TranscribeStream
	// partials: the ASR sends partial transcripts, so gated speech is
	// streamed to it for the word-count rule.
	partials bool
	// duck is the speaker's duck flag.
	duck *atomic.Bool

	vadStop     int // silent frames that end a segment
	// gap is how long without inbound frames ends speech, as vadStop
	// silent frames do: a muted or stalled track sends no frames at all.
	gap       time.Duration
	clk       clock.Clock
	lastFrame time.Time
	gapArmed  bool
	finalFrames int // gated speech frames beyond which an interruption is final

	scoring   bool // score VAD stops with turn
	assistant bool // the assistant is publishing audio

	speaking bool
	gated    bool
	speech   int // speech frames of the gated segment
	silent   int
	segment  int

	// turnPCM holds the open Turn's audio, at most maxTurnSamples. base is
	// the absolute sample index of turnPCM[0]; start is that of the
	// current speech onset.
	turnPCM []int16
	base    int64
	start   int64
	// stops marks the VAD stops not yet covered by a committed Turn.
	stops []stopMark

	// pros measures the Turns' prosody; nil when acoustic observations
	// are off. It follows the segment bookkeeping above.
	pros *prosody.Analyzer
	// emotion receives each committed Turn's audio for the emotion
	// classifier; nil when off.
	emotion   *inbox.Inbox[[]int16]
	suspended bool

	// roll keeps the pre-roll of an ASR stream that takes it; nil
	// otherwise. wrote reports the frame in hand was written to ASR.
	roll  *preRoll
	wrote bool
}

func newListener(cfg Config, duck *atomic.Bool) *listener {
	tt := cfg.TurnTaking.withDefaults()
	p, ok := cfg.ASR.(provider.PartialTranscriber)
	l := &listener{
		in:          inbox.New[listenerEvent](cfg.Counter),
		vad:         cfg.VAD,
		turn:        cfg.Turn,
		partials:    ok && p.Partials(),
		duck:        duck,
		vadStop:     frames(tt.VADStop),
		gap:         tt.VADStop,
		clk:         cfg.Clock,
		finalFrames: int(tt.FinalInterruption / audio.FrameDuration),
		turnPCM:     make([]int16, 0, maxTurnSamples),
	}
	if cfg.Prosody {
		l.pros = prosody.New(prosody.Config{})
	}
	return l
}

func (l *listener) handle(e listenerEvent) {
	if e.cmd != cmdFrame {
		l.command(e)
		return
	}
	if l.suspended {
		return
	}
	f := e.frame
	l.lastFrame = l.clk.Now()
	if l.roll != nil {
		l.wrote = false
		defer l.remember(f)
	}
	speech := l.vad.Speech(f) >= speechThreshold
	if l.pros != nil {
		l.pros.Frame(f, speech)
	}
	if speech {
		l.silent = 0
		onset := !l.speaking
		if onset {
			l.speaking = true
			l.armGap(l.gap)
			l.start = l.end()
			l.gated = l.assistant
			l.speech = 0
			if l.gated {
				l.duck.Store(true)
				l.ctl.Post(inbox.Urgent, overlapStarted{})
			}
			if l.roll != nil {
				l.roll.onset()
				if !l.gated || l.partials {
					l.roll.write()
				}
			}
		}
		l.keep(f)
		switch {
		case l.gated:
			l.speech++
			if l.speech > l.finalFrames {
				l.confirm()
			}
		case onset:
			l.ctl.Post(inbox.Normal, speechStarted{})
		}
		return
	}
	if !l.speaking {
		return
	}
	l.keep(f)
	l.silent++
	if l.silent < l.vadStop {
		return
	}
	l.endSpeech()
}

// armGap starts the frame-gap timer, unless it runs.
func (l *listener) armGap(d time.Duration) {
	if l.gapArmed {
		return
	}
	l.gapArmed = true
	l.clk.AfterFunc(d, func() { l.in.Post(inbox.Normal, listenerEvent{cmd: cmdGap}) })
}

// onGap ends the speech once no frame has arrived for the gap.
func (l *listener) onGap() {
	l.gapArmed = false
	if !l.speaking || l.suspended {
		return
	}
	if idle := l.clk.Now().Sub(l.lastFrame); idle < l.gap {
		l.armGap(l.gap - idle)
		return
	}
	l.endSpeech()
}

// endSpeech ends the current speech: a gated one is a backchannel, any
// other a segment, whose VAD stop goes to the controller and whose audio
// is committed to ASR.
func (l *listener) endSpeech() {
	l.speaking = false
	if l.gated {
		l.backchannel()
		return
	}
	ev := vadStopped{segment: l.segment}
	if l.scoring && l.turn != nil {
		if score, err := l.turn.EndOfTurn(l.turnPCM); err == nil {
			ev.score, ev.scored = score, true
		}
	}
	l.stops = append(l.stops, stopMark{segment: l.segment, at: l.end()})
	l.segment++
	if l.pros != nil {
		l.pros.EndSegment()
	}
	// Post before Commit, so the transcript always follows its VAD stop.
	l.ctl.Post(inbox.Normal, ev)
	if err := l.asr.Commit(ev.segment); err != nil {
		l.ctl.Post(inbox.Normal, transcribed{provider.Transcript{Segment: ev.segment, Err: err}})
	}
}

func (l *listener) command(e listenerEvent) {
	switch e.cmd {
	case cmdTurnEnded:
		l.turnEnded(e.arg)
	case cmdAssistant:
		l.assistant = e.arg != 0
		switch {
		case l.assistant || !l.gated:
		case l.silent > 0:
			// Playback ended after the gated speech: it stayed a
			// backchannel.
			l.speaking = false
			l.backchannel()
		default:
			l.confirm() // playback ended mid-speech: the user has the Floor
		}
	case cmdScoring:
		l.scoring = e.arg != 0
	case cmdConfirm:
		if l.gated && l.speaking {
			l.confirm()
		}
	case cmdReopen:
		if l.pros != nil {
			l.pros.Reopen()
		}
	case cmdGap:
		l.onGap()
	case cmdSuspend:
		l.suspended = e.arg != 0
		if l.suspended {
			l.discard()
			if l.roll != nil {
				l.roll.reset()
			}
		}
	}
}

// discard drops all Turn audio when the Session suspends. Speech in
// progress is closed as a segment of its own, so it does not run into the
// next Turn; no Turn claims its transcript. The prosody of the dropped
// Turn's segments is committed and thrown away, so the next Turn's
// observation does not include it.
func (l *listener) discard() {
	pending := len(l.stops) > 0 || l.speaking
	if l.speaking {
		if !l.gated || l.partials {
			_ = l.asr.Commit(l.segment)
			l.segment++
			if l.pros != nil {
				l.pros.DropSegment()
				l.pros.EndSegment()
			}
		} else if l.pros != nil {
			l.pros.DropSegment()
		}
	}
	if l.pros != nil && pending {
		l.pros.Commit(l.segment - 1)
	}
	l.speaking, l.gated = false, false
	l.speech, l.silent = 0, 0
	l.base += int64(len(l.turnPCM))
	l.turnPCM = l.turnPCM[:0]
	l.stops = l.stops[:0]
}

// confirm ends the gate on the current speech: the interruption is final.
// The speech so far goes to ASR and the controller starts a Turn.
func (l *listener) confirm() {
	l.gated = false
	if l.partials {
		// The gated speech was streamed already.
		l.ctl.Post(inbox.Normal, speechStarted{})
		return
	}
	if l.roll != nil {
		l.roll.write()
		l.wrote = true
	}
	pcm := l.turnPCM[max(0, l.start-l.base):]
	for len(pcm) > 0 {
		n := min(len(pcm), audio.InFrameSamples)
		// A failed write surfaces as the segment's transcript error.
		_ = l.asr.Write(pcm[:n:n])
		pcm = pcm[n:]
	}
	l.ctl.Post(inbox.Normal, speechStarted{})
}

// backchannel discards gated speech that stopped before the
// final-interruption threshold. It is never transcribed.
func (l *listener) backchannel() {
	l.gated = false
	l.turnPCM = l.turnPCM[:max(0, l.start-l.base)]
	if l.roll != nil {
		l.roll.drop()
	}
	if l.pros != nil {
		l.pros.DropSegment()
	}
	if l.partials {
		// Close the streamed speech as a segment of its own, so it does not
		// run into the next Turn; no Turn claims its transcript.
		_ = l.asr.Commit(l.segment)
		l.segment++
		if l.pros != nil {
			l.pros.EndSegment() // an empty segment keeps the numbering
		}
	}
	l.ctl.Post(inbox.Normal, backchannel{})
}

// turnEnded drops the committed Turn's audio, up to its last VAD stop.
// Speech that began after that stop belongs to the next Turn and is kept,
// even when it began before the command arrived.
func (l *listener) turnEnded(segment int) {
	if l.pros != nil {
		o := l.pros.Commit(segment)
		l.ctl.Post(inbox.Normal, observed{&o})
	}
	if l.emotion != nil {
		// Exactly one job per commit: the controller pairs results with
		// commits in order.
		var pcm []int16
		for _, m := range l.stops {
			if m.segment == segment {
				pcm = append(pcm, l.turnPCM[:max(0, min(m.at-l.base, int64(len(l.turnPCM))))]...)
			}
		}
		l.emotion.Post(inbox.Normal, pcm)
	}
	n := 0
	for _, m := range l.stops {
		if m.segment > segment {
			break
		}
		if m.segment == segment {
			drop := int(min(m.at-l.base, int64(len(l.turnPCM))))
			if drop > 0 {
				k := copy(l.turnPCM, l.turnPCM[drop:])
				l.turnPCM = l.turnPCM[:k]
				l.base += int64(drop)
			}
		}
		n++
	}
	l.stops = append(l.stops[:0], l.stops[n:]...)
}

// remember adds the frame in hand to the pre-roll window.
func (l *listener) remember(f audio.Frame) { l.roll.push(f, l.wrote) }

// end returns the absolute sample index just past the Turn audio.
func (l *listener) end() int64 { return l.base + int64(len(l.turnPCM)) }

// keep feeds f to ASR, unless gated and the ASR sends no partials, and to
// the Turn's audio window.
func (l *listener) keep(f audio.Frame) {
	if !l.gated || l.partials {
		// A failed write surfaces as the segment's transcript error.
		_ = l.asr.Write(f)
		l.wrote = true
	}
	if over := len(l.turnPCM) + len(f) - maxTurnSamples; over > 0 {
		n := copy(l.turnPCM, l.turnPCM[over:])
		l.turnPCM = l.turnPCM[:n]
		l.base += int64(over)
	}
	l.turnPCM = append(l.turnPCM, f...)
}
