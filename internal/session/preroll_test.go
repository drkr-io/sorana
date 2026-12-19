package session

import (
	"reflect"
	"testing"
	"time"

	"drkr.io/sorana/audio"
)

// preRollRecorder is an ASR stream that takes 300 ms of pre-roll. log
// lists what it got in order: "pre:<frames>/<dup frames>", or the frames
// written in a row, then "commit".
type preRollRecorder struct {
	asrRecorder
	log []any
	run int
}

func (a *preRollRecorder) Write(f audio.Frame) error {
	a.run++
	return a.asrRecorder.Write(f)
}

func (a *preRollRecorder) flush() {
	if a.run > 0 {
		a.log = append(a.log, a.run)
		a.run = 0
	}
}

func (a *preRollRecorder) Commit(segment int) error {
	a.flush()
	a.log = append(a.log, "commit")
	return a.asrRecorder.Commit(segment)
}

func (a *preRollRecorder) PreRoll() time.Duration { return 300 * time.Millisecond }

func (a *preRollRecorder) WritePreRoll(pcm []int16, dup int) error {
	a.flush()
	a.log = append(a.log, [2]int{len(pcm) / audio.InFrameSamples, dup / audio.InFrameSamples})
	return nil
}

func newPreRollRig(t *testing.T) (*listenerRig, *preRollRecorder) {
	r := newListenerRig(t)
	st := &preRollRecorder{}
	r.l.asr = st
	r.l.roll = newPreRoll(st)
	return r, st
}

// Each onset sends the 300 ms before it ahead of its speech; frames the
// previous segment already sent count as duplicates.
func TestPreRollAtOnset(t *testing.T) {
	r, st := newPreRollRig(t)
	r.feed(20, false)
	r.feed(10, true)
	r.feed(15, false) // VAD stop: segment 0 sends its trailing silence
	r.feed(5, false)  // not sent
	r.feed(10, true)
	r.feed(15, false)
	want := []any{[2]int{15, 0}, 25, "commit", [2]int{15, 10}, 25, "commit"}
	if !reflect.DeepEqual(st.log, want) {
		t.Fatalf("ASR got %v, want %v", st.log, want)
	}
}

// Gated speech without partials sends its pre-roll only once it is
// confirmed, and a backchannel sends none.
func TestPreRollGated(t *testing.T) {
	r, st := newPreRollRig(t)
	r.l.handle(listenerEvent{cmd: cmdAssistant, arg: 1})
	r.feed(25, true) // backchannel
	r.feed(15, false)
	if len(st.log) != 0 || st.run != 0 {
		t.Fatalf("backchannel reached ASR: %v", st.log)
	}
	r.feed(26, true) // final interruption on the 26th frame
	r.feed(4, true)
	r.feed(15, false)
	want := []any{[2]int{15, 0}, 45, "commit"}
	if !reflect.DeepEqual(st.log, want) {
		t.Fatalf("ASR got %v, want %v", st.log, want)
	}
}
