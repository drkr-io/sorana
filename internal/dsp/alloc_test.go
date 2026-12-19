package dsp

import (
	"fmt"
	"testing"

	"drkr.io/sorana/audio"
)

// framePath is one steady-state operation on the per-frame path, set up
// with its buffers already warm.
type framePath struct {
	name string
	run  func()
}

func framePaths(t testing.TB) []framePath {
	t.Helper()
	var paths []framePath

	for _, c := range resampleCases {
		r, err := NewResampler(c.in, c.out)
		if err != nil {
			t.Fatal(err)
		}
		src := sweep(c.in, 100, 3000, 0.02, 0.5)
		dst := make([]int16, r.OutLen(len(src)))
		paths = append(paths, framePath{fmt.Sprintf("resample/%d-%d", c.in, c.out), func() { r.Process(dst, src) }})
	}

	in := opusSweep()
	frames := len(in) / audio.OutFrameSamples
	packets := encodeAll(t, in)
	for _, rate := range []int{audio.InRate, audio.OutRate} {
		dec, err := NewDecoder(rate)
		if err != nil {
			t.Fatal(err)
		}
		i := 0
		decode := func() {
			if _, err := dec.Decode(packets[i%len(packets)]); err != nil {
				panic(err)
			}
			i++
		}
		decode()
		paths = append(paths,
			framePath{fmt.Sprintf("decode/%d", rate), decode},
			framePath{fmt.Sprintf("conceal/%d", rate), func() {
				if _, err := dec.Conceal(); err != nil {
					panic(err)
				}
			}},
		)
	}

	enc, err := NewEncoder(DefaultBitrate)
	if err != nil {
		t.Fatal(err)
	}
	packet := make([]byte, MaxPacketBytes)
	j := 0
	paths = append(paths, framePath{"encode", func() {
		f := in[(j%frames)*audio.OutFrameSamples : (j%frames+1)*audio.OutFrameSamples]
		if _, err := enc.Encode(f, packet); err != nil {
			panic(err)
		}
		j++
	}})

	ring := NewRing(audio.OutFrameSamples, 4)
	frame := make(audio.Frame, audio.OutFrameSamples)
	paths = append(paths, framePath{"ring", func() {
		ring.Push(frame)
		ring.Push(frame)
		ring.Pop(frame)
	}})
	return paths
}

// warmUp runs a path enough times for lazily sized buffers, such as the
// pion/opus encoder's scratch space, to reach their steady-state size.
func warmUp(p framePath) {
	for range 50 {
		p.run()
	}
}

// TestFramePathDoesNotAllocate holds the frame path to zero allocations in
// steady state. AllocsPerRun truncates its average, so each run is counted
// alone to catch an occasional allocation too.
func TestFramePathDoesNotAllocate(t *testing.T) {
	for _, p := range framePaths(t) {
		warmUp(p)
		var n float64
		for range 100 {
			n += testing.AllocsPerRun(1, p.run)
		}
		if n != 0 {
			t.Errorf("%s: %.0f allocations in 100 frames, want 0", p.name, n)
		}
	}
}

func BenchmarkFramePath(b *testing.B) {
	for _, p := range framePaths(b) {
		b.Run(p.name, func(b *testing.B) {
			b.ReportAllocs()
			warmUp(p)
			for b.Loop() {
				p.run()
			}
		})
	}
}
