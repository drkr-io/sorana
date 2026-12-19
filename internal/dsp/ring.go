package dsp

import (
	"sync"

	"drkr.io/sorana/audio"
)

// Ring is a bounded, lossy FIFO of fixed-size frames for an audio edge
// between goroutines. When full, Push overwrites the oldest frame and counts
// it as dropped, so a slow consumer hears recent audio rather than stale
// audio. Frames are copied in and out of preallocated storage, so Push and
// Pop do not allocate. A Ring is safe for concurrent use.
type Ring struct {
	mu      sync.Mutex
	buf     []int16 // capacity frames of size samples each
	size    int
	slots   int
	head    int // slot of the oldest frame
	n       int // frames held
	dropped uint64
}

// NewRing returns a Ring holding up to capacity frames of size samples.
func NewRing(size, capacity int) *Ring {
	if size <= 0 || capacity <= 0 {
		panic("audio: ring size and capacity must be positive")
	}
	return &Ring{buf: make([]int16, size*capacity), size: size, slots: capacity}
}

// Push copies f into the ring, dropping the oldest frame if it is full.
// f must hold exactly the ring's frame size.
func (r *Ring) Push(f audio.Frame) {
	if len(f) != r.size {
		panic("audio: ring frame size mismatch")
	}
	r.mu.Lock()
	slot := (r.head + r.n) % r.slots
	if r.n == r.slots {
		r.head = (r.head + 1) % r.slots
		r.dropped++
	} else {
		r.n++
	}
	copy(r.buf[slot*r.size:(slot+1)*r.size], f)
	r.mu.Unlock()
}

// Pop copies the oldest frame into dst, which must hold the ring's frame
// size, and reports whether there was one.
func (r *Ring) Pop(dst audio.Frame) bool {
	if len(dst) != r.size {
		panic("audio: ring frame size mismatch")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.n == 0 {
		return false
	}
	copy(dst, r.buf[r.head*r.size:(r.head+1)*r.size])
	r.head = (r.head + 1) % r.slots
	r.n--
	return true
}

// Len returns the number of frames held.
func (r *Ring) Len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.n
}

// Dropped returns the number of frames dropped since the ring was made.
func (r *Ring) Dropped() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.dropped
}

// Clear discards every frame held without counting them as dropped, as on a
// flush.
func (r *Ring) Clear() {
	r.mu.Lock()
	r.head, r.n = 0, 0
	r.mu.Unlock()
}
