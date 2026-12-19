package session

import (
	"drkr.io/sorana/audio"
	"drkr.io/sorana/provider"
)

// preRoll keeps the latest inbound frames for an ASR stream that takes
// pre-roll, and which of them were written to it, so the audio just
// before a speech onset goes out with the onset and audio sent twice is
// counted as duplicate. It is owned by the listener goroutine and does
// not allocate per frame.
type preRoll struct {
	st    provider.PreRollStream
	buf   []int16 // slots frames
	sent  []bool  // per slot: written to the stream
	slots int
	head  int // slot of the oldest frame
	n     int // frames held

	// snap is the pending onset's pre-roll, dup samples of it sent
	// before; held until the speech reaches the stream.
	snap []int16
	dup  int
	held bool
}

// newPreRoll returns the pre-roll for st, or nil when st takes none.
func newPreRoll(st provider.TranscribeStream) *preRoll {
	p, ok := st.(provider.PreRollStream)
	if !ok {
		return nil
	}
	slots := int(p.PreRoll() / audio.FrameDuration)
	if slots <= 0 {
		return nil
	}
	return &preRoll{
		st:    p,
		buf:   make([]int16, slots*audio.InFrameSamples),
		sent:  make([]bool, slots),
		slots: slots,
		snap:  make([]int16, 0, slots*audio.InFrameSamples),
	}
}

// push remembers f, which was written to the stream or not. A frame of
// another size breaks the window: it starts over.
func (r *preRoll) push(f audio.Frame, written bool) {
	if len(f) != audio.InFrameSamples {
		r.n = 0
		return
	}
	slot := (r.head + r.n) % r.slots
	if r.n == r.slots {
		r.head = (r.head + 1) % r.slots
	} else {
		r.n++
	}
	copy(r.buf[slot*audio.InFrameSamples:(slot+1)*audio.InFrameSamples], f)
	r.sent[slot] = written
}

// onset takes the frames held, all from before the onset, as its
// pre-roll.
func (r *preRoll) onset() {
	r.snap, r.dup = r.snap[:0], 0
	for i := range r.n {
		slot := (r.head + i) % r.slots
		r.snap = append(r.snap, r.buf[slot*audio.InFrameSamples:(slot+1)*audio.InFrameSamples]...)
		if r.sent[slot] {
			r.dup += audio.InFrameSamples
		}
	}
	r.held = true
}

// write sends the pending pre-roll once the onset's speech reaches the
// stream. Every frame held is then sent: the pre-roll, or the speech
// after it.
func (r *preRoll) write() {
	if !r.held {
		return
	}
	r.held = false
	// A failed write surfaces as the segment's transcript error.
	_ = r.st.WritePreRoll(r.snap, r.dup)
	for i := range r.sent {
		r.sent[i] = true
	}
}

// drop forgets the pending pre-roll: its speech was a backchannel.
func (r *preRoll) drop() { r.held = false }

// reset forgets everything, as when the Session suspends.
func (r *preRoll) reset() {
	r.n, r.held = 0, false
}
