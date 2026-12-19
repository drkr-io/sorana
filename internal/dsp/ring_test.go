package dsp

import (
	"sync"
	"testing"

	"drkr.io/sorana/audio"
)

func frameOf(size int, v int16) audio.Frame {
	f := make(audio.Frame, size)
	for i := range f {
		f[i] = v
	}
	return f
}

func TestRingDropsOldest(t *testing.T) {
	r := NewRing(4, 3)
	for v := range int16(5) {
		r.Push(frameOf(4, v))
	}
	if r.Len() != 3 || r.Dropped() != 2 {
		t.Fatalf("len %d dropped %d, want 3 and 2", r.Len(), r.Dropped())
	}
	dst := make(audio.Frame, 4)
	for want := int16(2); want < 5; want++ {
		if !r.Pop(dst) {
			t.Fatalf("ring empty before frame %d", want)
		}
		for _, v := range dst {
			if v != want {
				t.Fatalf("popped frame %v, want all %d", dst, want)
			}
		}
	}
	if r.Pop(dst) {
		t.Fatal("popped from an empty ring")
	}
}

func TestRingCopiesFrames(t *testing.T) {
	r := NewRing(2, 2)
	f := frameOf(2, 7)
	r.Push(f)
	f[0] = 9
	dst := make(audio.Frame, 2)
	r.Pop(dst)
	if dst[0] != 7 {
		t.Fatalf("ring aliased the pushed frame: got %d", dst[0])
	}
}

func TestRingClearDoesNotCountDrops(t *testing.T) {
	r := NewRing(1, 2)
	r.Push(audio.Frame{1})
	r.Push(audio.Frame{2})
	r.Clear()
	if r.Len() != 0 || r.Dropped() != 0 {
		t.Fatalf("len %d dropped %d after Clear", r.Len(), r.Dropped())
	}
	r.Push(audio.Frame{3})
	dst := audio.Frame{0}
	if !r.Pop(dst) || dst[0] != 3 {
		t.Fatalf("popped %v after Clear, want 3", dst)
	}
}

// TestRingConcurrent runs a producer against a slower consumer: frames come
// out in order, and every frame is popped, dropped or still held.
func TestRingConcurrent(t *testing.T) {
	const pushes = 5000
	r := NewRing(audio.InFrameSamples, 8)
	var wg sync.WaitGroup
	wg.Go(func() {
		f := make(audio.Frame, audio.InFrameSamples)
		for i := range pushes {
			f[0], f[audio.InFrameSamples-1] = int16(i), int16(i)
			r.Push(f)
		}
	})
	popped := 0
	last := -1
	dst := make(audio.Frame, audio.InFrameSamples)
	check := func() {
		for r.Pop(dst) {
			v := int(dst[0])
			if dst[audio.InFrameSamples-1] != dst[0] {
				t.Fatalf("torn frame: %d and %d", dst[0], dst[audio.InFrameSamples-1])
			}
			if v <= last {
				t.Fatalf("frame %d after %d", v, last)
			}
			last = v
			popped++
		}
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	for running := true; running; {
		select {
		case <-done:
			running = false
		default:
		}
		check()
	}
	if got := uint64(popped) + r.Dropped(); got != pushes {
		t.Fatalf("popped %d + dropped %d = %d, want %d", popped, r.Dropped(), got, pushes)
	}
}
