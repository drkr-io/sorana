package replay

import (
	"runtime"
	"testing"
	"time"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/session"
)

// sample is a Session's memory at one point of a call.
type sample struct {
	at         time.Duration
	heap       uint64 // live heap after a collection, in bytes
	goroutines int
	fp         session.Footprint
}

func record(samples *[]sample) func(time.Duration, *session.Session) {
	return func(at time.Duration, s *session.Session) {
		runtime.GC()
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		*samples = append(*samples, sample{at: at, heap: ms.HeapAlloc, goroutines: runtime.NumGoroutine(), fp: s.Footprint()})
	}
}

// An hour of silence costs nothing: no ASR upload, no synthesis, and no
// Agent message after session.started.
func TestHourOfSilence(t *testing.T) {
	var samples []sample
	c := Silence(time.Hour)
	c.Every, c.Sample = 10*time.Minute, record(&samples)
	res, err := c.Run()
	if err != nil {
		t.Fatal(err)
	}
	if res.ASRRequests != 0 || res.Syntheses != 0 || res.Published != 0 {
		t.Errorf("silence used providers: %d ASR requests, %d syntheses, %d frames published",
			res.ASRRequests, res.Syntheses, res.Published)
	}
	for kind, n := range res.Messages {
		if kind != "session_started" {
			t.Errorf("silence sent the Agent %d %s", n, kind)
		}
	}
	checkFlat(t, samples, 0)
}

// An eight-hour conversation keeps its memory, goroutines and buffers
// flat once the first hour has warmed them.
func TestEightHourCallBounded(t *testing.T) {
	if testing.Short() {
		t.Skip("eight hours of virtual time take tens of seconds")
	}
	var samples []sample
	c := Conversation(8 * time.Hour)
	c.Every, c.Sample = 30*time.Minute, record(&samples)
	res, err := c.Run()
	if err != nil {
		t.Fatal(err)
	}
	// The call did what it claims: a Turn every 6 s on average, every
	// first Response interrupted and every second one heard in full.
	cycles := int(8 * time.Hour / (12 * time.Second))
	completed := res.States[soranav1.ResponseStateKind_RESPONSE_STATE_KIND_COMPLETED]
	interrupted := res.States[soranav1.ResponseStateKind_RESPONSE_STATE_KIND_INTERRUPTED]
	if got := res.Messages["turn_transcript"]; got < 2*cycles-2 {
		t.Errorf("%d Turns committed, want about %d", got, 2*cycles)
	}
	if completed < cycles-1 || interrupted < cycles-1 {
		t.Errorf("%d Responses completed and %d interrupted, want about %d each", completed, interrupted, cycles)
	}
	if got := res.Messages["delivery_report"]; got < cycles-1 {
		t.Errorf("%d Delivery reports, want one per interruption (%d)", got, cycles)
	}
	checkFlat(t, samples, 2)
}

// checkFlat compares every sample after the warm-up ones with the last
// warm-up sample: the heap may differ only by noise, and goroutines and
// Session buffers must not grow at all.
func checkFlat(t *testing.T, samples []sample, warm int) {
	t.Helper()
	// heapSlack absorbs allocator noise; growth with the call's length
	// would pass it within the first hours.
	const heapSlack = 512 << 10
	if len(samples) <= warm {
		t.Fatalf("%d samples, want more than %d", len(samples), warm)
	}
	base := samples[max(warm, 1)-1]
	for _, s := range samples[warm:] {
		t.Logf("%v: heap %d KiB, %d goroutines, %+v", s.at, s.heap>>10, s.goroutines, s.fp)
		if s.heap > base.heap+heapSlack {
			t.Errorf("%v: heap %d KiB, was %d KiB at %v", s.at, s.heap>>10, base.heap>>10, base.at)
		}
		if s.goroutines > base.goroutines {
			t.Errorf("%v: %d goroutines, was %d at %v", s.at, s.goroutines, base.goroutines, base.at)
		}
		if s.fp.Inboxes > base.fp.Inboxes || s.fp.Queue > base.fp.Queue || s.fp.TurnAudio > base.fp.TurnAudio {
			t.Errorf("%v: buffers grew to %+v, were %+v at %v", s.at, s.fp, base.fp, base.at)
		}
		// The controller keeps the last 16 Heard ledgers and only the
		// open Turn and its Responses.
		if s.fp.Ledger > 16 || s.fp.Responses > 2 || s.fp.Segments > 2 || s.fp.Stops > 2 ||
			s.fp.Observing > 0 || s.fp.Cues > 0 {
			t.Errorf("%v: conversation state %+v not bounded", s.at, s.fp)
		}
	}
}
