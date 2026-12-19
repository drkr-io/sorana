package session

import (
	"context"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"drkr.io/sorana/audio"
	"drkr.io/sorana/internal/inbox"
	"drkr.io/sorana/internal/testsupport/fake"
	"drkr.io/sorana/internal/testsupport/vclock"
)

// asrRecorder records what the listener hands to ASR.
type asrRecorder struct {
	samples int // written since the last Commit
	commits []int
	written []int // samples per committed segment
}

func (a *asrRecorder) Write(f audio.Frame) error { a.samples += len(f); return nil }

func (a *asrRecorder) Commit(segment int) error {
	a.commits = append(a.commits, segment)
	a.written = append(a.written, a.samples)
	a.samples = 0
	return nil
}

func (a *asrRecorder) Close() error { return nil }

// scoreRecorder records the Turn audio length the turn detector scores.
type scoreRecorder struct{ lens []int }

func (d *scoreRecorder) EndOfTurn(pcm []int16) (float32, error) {
	d.lens = append(d.lens, len(pcm))
	return 0.9, nil
}

type listenerRig struct {
	l   *listener
	asr *asrRecorder
	det *scoreRecorder
	tr  *vclock.Tracker
	clk *vclock.Clock

	mu     sync.Mutex
	events []string
}

func newListenerRig(t *testing.T) *listenerRig {
	t.Helper()
	r := &listenerRig{asr: &asrRecorder{}, det: &scoreRecorder{}, tr: vclock.NewTracker()}
	r.clk = vclock.New(r.tr)
	r.l = newListener(Config{VAD: fake.VAD{Threshold: 500}, Turn: r.det, Clock: r.clk, Counter: r.tr}, new(atomic.Bool))
	r.l.asr, r.l.scoring = r.asr, true
	r.l.ctl = inbox.New[any](r.tr)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.l.ctl.Serve(ctx, func(e any) {
			r.mu.Lock()
			defer r.mu.Unlock()
			switch e.(type) {
			case speechStarted:
				r.events = append(r.events, "speech")
			case vadStopped:
				r.events = append(r.events, "stop")
			case backchannel:
				r.events = append(r.events, "backchannel")
			}
		})
	}()
	t.Cleanup(func() { cancel(); <-done })
	return r
}

// feed hands the listener n frames of speech or silence.
func (r *listenerRig) feed(n int, speech bool) {
	var amp int16
	if speech {
		amp = 1000
	}
	for range n {
		f := make(audio.Frame, audio.InFrameSamples)
		for i := range f {
			f[i] = amp
		}
		r.l.handle(listenerEvent{frame: f})
	}
}

func (r *listenerRig) eventsSoFar(t *testing.T) []string {
	t.Helper()
	if err := r.tr.WaitIdle(time.Second); err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.events...)
}

// A commit's reset can reach the listener after the next Turn's speech has
// begun. That speech must stay in the Turn audio the detector scores.
func TestTurnEndedKeepsNextTurnOnset(t *testing.T) {
	r := newListenerRig(t)
	r.feed(10, true)
	r.feed(15, false) // VAD stop: segment 0
	r.feed(5, true)   // next Turn's onset
	r.l.handle(listenerEvent{cmd: cmdTurnEnded, arg: 0})
	r.feed(10, true)
	r.feed(15, false) // VAD stop: segment 1

	want := []int{25 * audio.InFrameSamples, 30 * audio.InFrameSamples}
	if !reflect.DeepEqual(r.det.lens, want) {
		t.Fatalf("scored Turn audio = %v samples, want %v", r.det.lens, want)
	}
}

// A muted or stalled track sends no frames at all, so no silence follows
// the speech: the frame gap ends it as a VAD stop instead. Frames that keep
// coming, however sparse, do not.
func TestSpeechEndsWhenFramesStop(t *testing.T) {
	r := newListenerRig(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); r.l.in.Serve(ctx, r.l.handle) }()
	t.Cleanup(func() { cancel(); <-done })
	post := func(n int) {
		for range n {
			f := make(audio.Frame, audio.InFrameSamples)
			for i := range f {
				f[i] = 1000
			}
			r.l.in.Post(inbox.Normal, listenerEvent{frame: f})
		}
	}
	run := func(d time.Duration) {
		if err := r.clk.RunFor(d); err != nil {
			t.Fatal(err)
		}
	}

	post(10)
	run(r.l.gap * 3 / 4)
	post(1) // a late frame keeps the speech going
	run(r.l.gap / 2)
	if got := r.eventsSoFar(t); !reflect.DeepEqual(got, []string{"speech"}) {
		t.Fatalf("events while frames trickle in = %v, want [speech]", got)
	}
	run(r.l.gap / 2)
	if got := r.eventsSoFar(t); !reflect.DeepEqual(got, []string{"speech", "stop"}) {
		t.Fatalf("events after the frames stopped = %v, want [speech stop]", got)
	}
	if !reflect.DeepEqual(r.asr.commits, []int{0}) {
		t.Fatalf("ASR commits = %v, want [0]", r.asr.commits)
	}

	post(5) // speech after the gap is a new segment
	run(r.l.gap)
	if got := r.eventsSoFar(t); !reflect.DeepEqual(got, []string{"speech", "stop", "speech", "stop"}) {
		t.Fatalf("events = %v, want [speech stop speech stop]", got)
	}
}

// Speech during playback reaches neither ASR nor the controller until it
// exceeds the final-interruption threshold; shorter speech is only a
// backchannel.
func TestGatedSpeechDuringPlayback(t *testing.T) {
	r := newListenerRig(t)
	r.l.handle(listenerEvent{cmd: cmdAssistant, arg: 1})
	r.feed(25, true) // 500 ms: not more than the threshold
	r.feed(15, false)
	if got := r.eventsSoFar(t); !reflect.DeepEqual(got, []string{"backchannel"}) {
		t.Fatalf("events = %v, want [backchannel]", got)
	}
	if r.asr.samples != 0 || len(r.asr.commits) != 0 || len(r.det.lens) != 0 {
		t.Fatalf("backchannel reached ASR (%d samples, commits %v) or the detector (%v)", r.asr.samples, r.asr.commits, r.det.lens)
	}

	r.feed(26, true) // final interruption on the 26th frame
	if got := r.eventsSoFar(t); !reflect.DeepEqual(got, []string{"backchannel", "speech"}) {
		t.Fatalf("events = %v, want [backchannel speech]", got)
	}
	r.feed(4, true)
	r.feed(15, false)
	if got := r.eventsSoFar(t); !reflect.DeepEqual(got, []string{"backchannel", "speech", "stop"}) {
		t.Fatalf("events = %v, want [backchannel speech stop]", got)
	}
	// ASR gets the whole segment from its onset, but not the backchannel.
	if want := []int{45 * audio.InFrameSamples}; !reflect.DeepEqual(r.asr.written, want) {
		t.Fatalf("ASR segments = %v samples, want %v", r.asr.written, want)
	}
	if want := []int{45 * audio.InFrameSamples}; !reflect.DeepEqual(r.det.lens, want) {
		t.Fatalf("scored Turn audio = %v samples, want %v", r.det.lens, want)
	}
}
