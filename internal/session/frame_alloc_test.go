package session

import (
	"context"
	"testing"
	"time"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/audio"
	"drkr.io/sorana/internal/clock"
	"drkr.io/sorana/internal/testsupport/fake"
)

// stepClock is a clock whose timers never fire on their own: the frame
// path tests post the speaker's ticks themselves. Its timers, like the
// real clock's, re-arm without allocating.
type stepClock struct{ now time.Time }

func (c *stepClock) Now() time.Time { return c.now }

func (c *stepClock) AfterFunc(time.Duration, func()) clock.Timer { return stepTimer{} }

type stepTimer struct{}

func (stepTimer) Stop() bool               { return false }
func (stepTimer) Reset(time.Duration) bool { return false }

// discardTransport publishes into nothing.
type discardTransport struct{}

func (discardTransport) Start(context.Context, func(audio.Frame)) error { return nil }
func (discardTransport) Publish(audio.Frame) error                      { return nil }

// discardASR accepts audio and never transcribes it.
type discardASR struct{}

func (discardASR) Write(audio.Frame) error { return nil }
func (discardASR) Commit(int) error        { return nil }
func (discardASR) Close() error            { return nil }

// framePath is one steady-state step of a Session's per-frame work, set up
// with its buffers warm.
type framePath struct {
	name string
	run  func()
}

// frameRig is a Session's controller, listener and speaker without their
// goroutines; drain runs the controller on what was posted to it.
type frameRig struct {
	ctl   *controller
	lis   *listener
	spk   *speaker
	drain func()
}

func newFrameRig() *frameRig {
	cfg := Config{
		ID: "s1", Clock: &stepClock{now: time.Unix(0, 0)}, Transport: discardTransport{},
		VAD: fake.VAD{Threshold: 500}, Agent: func(*soranav1.EngineMessage) {},
	}
	spk := newSpeaker(cfg)
	lis := newListener(cfg, &spk.duck)
	ctl := newController(context.Background(), cfg, lis, spk)
	spk.ctl, lis.ctl, lis.asr = ctl.in, ctl.in, discardASR{}
	// A done context makes Serve return once the inbox is empty.
	done, cancel := context.WithCancel(context.Background())
	cancel()
	return &frameRig{ctl: ctl, lis: lis, spk: spk, drain: func() { ctl.in.Serve(done, ctl.handle) }}
}

// sessionFramePaths returns the listener's frame path in silence and in
// speech, and the speaker's paced publishing of a Response together with
// the controller handling its position reports.
func sessionFramePaths() []framePath {
	speech := make(audio.Frame, audio.InFrameSamples)
	for i := range speech {
		speech[i] = 1000
	}
	listen := func(f audio.Frame) func() {
		rig := newFrameRig()
		return func() {
			rig.lis.handle(listenerEvent{frame: f})
			rig.drain()
		}
	}

	// One Response is speaking; its audio arrives in 25-frame chunks.
	const chunkFrames = 25
	rig := newFrameRig()
	r := &response{
		id: "r1", gen: 1, started: true,
		state: soranav1.ResponseStateKind_RESPONSE_STATE_KIND_SPEAKING,
	}
	rig.ctl.gen, rig.ctl.active, rig.ctl.responses = 1, r, []*response{r}
	rig.ctl.assistant = true // as the listener was told
	rig.spk.activeGen.Store(1)
	pcm := make([]int16, chunkFrames*audio.OutFrameSamples)
	frames := 0
	speak := func() {
		if frames%chunkFrames == 0 {
			rig.spk.handle(speakerEvent{cmd: spkChunk, chunk: chunk{response: r.id, gen: r.gen, pcm: pcm}})
		} else {
			rig.spk.handle(speakerEvent{cmd: spkTick})
		}
		frames++
		rig.drain()
	}
	return []framePath{
		{"listener-silence", listen(make(audio.Frame, audio.InFrameSamples))},
		{"listener-speech", listen(speech)},
		{"speaker", speak},
	}
}

// warmUp runs a path long enough for its buffers to reach their
// steady-state size and the listener to pass a speech onset.
func warmUp(p framePath) {
	for range 200 {
		p.run()
	}
}

// TestFramePathDoesNotAllocate holds the Session's per-frame work to zero
// allocations in steady state. AllocsPerRun truncates its average, so each
// frame is counted alone to catch an occasional allocation, such as a
// position report every fifth frame.
func TestFramePathDoesNotAllocate(t *testing.T) {
	for _, p := range sessionFramePaths() {
		warmUp(p)
		var n float64
		for range 500 {
			n += testing.AllocsPerRun(1, p.run)
		}
		if n != 0 {
			t.Errorf("%s: %.0f allocations in 500 frames, want 0", p.name, n)
		}
	}
}

func BenchmarkFramePath(b *testing.B) {
	for _, p := range sessionFramePaths() {
		b.Run(p.name, func(b *testing.B) {
			b.ReportAllocs()
			warmUp(p)
			for b.Loop() {
				p.run()
			}
		})
	}
}
