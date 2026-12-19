package policy

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"drkr.io/sorana/expression"
	"drkr.io/sorana/internal/provider/perr"
	"drkr.io/sorana/provider"
)

// scriptSynth is a fake TTS: open n fails with openErr[n] when set;
// otherwise its stream fails at Close with closeErr[n] when set, or
// delivers one audio chunk per Write and then a Final chunk.
type scriptSynth struct {
	mu       sync.Mutex
	opens    int
	openErr  []error
	closeErr []error
	written  [][]string
}

func (f *scriptSynth) Open(_ context.Context, sink func(provider.Synthesis)) (provider.SynthesisStream, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := f.opens
	f.opens++
	if n < len(f.openErr) && f.openErr[n] != nil {
		return nil, f.openErr[n]
	}
	f.written = append(f.written, nil)
	var cerr error
	if n < len(f.closeErr) {
		cerr = f.closeErr[n]
	}
	return &scriptStream{f: f, n: len(f.written) - 1, sink: sink, err: cerr}, nil
}

func (f *scriptSynth) state() (int, [][]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.opens, slices.Clone(f.written)
}

type scriptStream struct {
	f    *scriptSynth
	n    int
	sink func(provider.Synthesis)
	err  error
}

func (s *scriptStream) Write(t string, _ []expression.Placement) (int, error) {
	s.f.mu.Lock()
	s.f.written[s.n] = append(s.f.written[s.n], t)
	s.f.mu.Unlock()
	return 0, nil
}

func (s *scriptStream) Close() error {
	s.f.mu.Lock()
	written := len(s.f.written[s.n])
	s.f.mu.Unlock()
	if s.err != nil {
		s.sink(provider.Synthesis{Final: true, Err: s.err})
		return nil
	}
	for i := range written {
		s.sink(provider.Synthesis{Segment: i, PCM: make([]int16, 480)})
	}
	s.sink(provider.Synthesis{Segment: max(written-1, 0), Final: true})
	return nil
}

// collector gathers a stream's chunks until its Final one.
type collector struct {
	mu     sync.Mutex
	chunks []provider.Synthesis
	done   chan struct{}
}

func newCollector() *collector { return &collector{done: make(chan struct{})} }

func (c *collector) sink(s provider.Synthesis) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.chunks = append(c.chunks, s)
	if s.Final {
		close(c.done)
	}
}

func (c *collector) wait(t *testing.T) []provider.Synthesis {
	t.Helper()
	select {
	case <-c.done:
	case <-time.After(5 * time.Second):
		t.Fatal("no Final chunk")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.chunks)
}

type ttsFixture struct {
	clk    *manualClock
	health *healthLog
	meter  *meter
	tts    *TTS
}

func newTTSFixture(t *testing.T, entries ...TTSEntry) *ttsFixture {
	f := &ttsFixture{clk: newClock(), health: &healthLog{}, meter: &meter{}}
	p, err := NewTTS(TTSOptions{
		Entries: entries, Clock: f.clk, Meter: f.meter,
		Monitor: NewMonitor(f.clk, time.Minute, f.health.add),
	})
	if err != nil {
		t.Fatal(err)
	}
	f.tts = p
	return f
}

func speak(t *testing.T, s provider.Synthesizer, parts ...string) (*collector, error) {
	t.Helper()
	c := newCollector()
	st, err := s.Open(context.Background(), c.sink)
	if err != nil {
		return nil, err
	}
	for _, p := range parts {
		if _, err := st.Write(p, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	return c, nil
}

func transient(status int) error {
	return &perr.Error{Kind: perr.TTS, Provider: "adapter", Class: perr.Transient, Status: status}
}

func TestTTSRetriesTransientBeforeAudio(t *testing.T) {
	synth := &scriptSynth{closeErr: []error{transient(502)}}
	f := newTTSFixture(t, TTSEntry{Entry: Entry{Name: "primary"}, Synth: synth})
	c, err := speak(t, f.tts.ForSession("s1"), "Hello. ", "How are you?")
	if err != nil {
		t.Fatal(err)
	}
	chunks := c.wait(t)
	last := chunks[len(chunks)-1]
	if last.Err != nil || len(chunks) != 3 || chunks[0].Segment != 0 || chunks[1].Segment != 1 {
		t.Fatalf("chunks %+v: want the retry's audio for both segments", chunks)
	}
	opens, written := synth.state()
	if opens != 2 || !slices.Equal(written[1], []string{"Hello. ", "How are you?"}) {
		t.Fatalf("%d opens, written %q: want the text rewritten once", opens, written)
	}
	var retried int
	for _, e := range f.meter.recorded() {
		if e.Retry {
			retried += e.Chars
		}
	}
	if retried != len("Hello. How are you?") {
		t.Fatalf("retry recorded %d duplicate characters", retried)
	}
}

func TestTTSRetriesOpenOnce(t *testing.T) {
	synth := &scriptSynth{openErr: []error{transient(0), transient(0)}}
	f := newTTSFixture(t, TTSEntry{Entry: Entry{Name: "primary"}, Synth: synth})
	_, err := speak(t, f.tts.ForSession("s1"), "Hello.")
	var pe *perr.Error
	if !errors.As(err, &pe) || pe.Class != perr.Transient || pe.Provider != "primary" {
		t.Fatalf("got %v, want transient from primary", err)
	}
	if opens, _ := synth.state(); opens != 2 {
		t.Fatalf("%d opens, want one retry", opens)
	}
}

func TestTTSNeverRetriesRateLimited(t *testing.T) {
	quota := &perr.Error{Kind: perr.TTS, Provider: "adapter", Class: perr.RateLimited, Status: 429, Code: "quota_exceeded"}
	synth := &scriptSynth{closeErr: []error{quota}}
	f := newTTSFixture(t, TTSEntry{Entry: Entry{Name: "primary"}, Synth: synth})
	s := f.tts.ForSession("s1")
	c, err := speak(t, s, "Hello.")
	if err != nil {
		t.Fatal(err)
	}
	chunks := c.wait(t)
	if !perr.IsClass(chunks[len(chunks)-1].Err, perr.RateLimited) {
		t.Fatalf("chunks %+v: want a rate-limited failure", chunks)
	}
	if opens, _ := synth.state(); opens != 1 {
		t.Fatalf("%d opens, want no retry", opens)
	}
	if h := f.health.all(); len(h) != 1 || !h[0].Exhausted || h[0].Kind != perr.TTS {
		t.Fatalf("health %+v", h)
	}
	if _, err := speak(t, s, "Again."); !perr.IsClass(err, perr.Exhausted) {
		t.Fatalf("got %v while cooling down, want exhausted", err)
	}
}

func TestTTSNeverRetriesRejected(t *testing.T) {
	rejected := &perr.Error{Kind: perr.TTS, Provider: "adapter", Class: perr.Rejected, Status: 401}
	synth := &scriptSynth{openErr: []error{rejected}}
	f := newTTSFixture(t, TTSEntry{Entry: Entry{Name: "primary"}, Synth: synth})
	if _, err := speak(t, f.tts.ForSession("s1"), "Hello."); !perr.IsClass(err, perr.Rejected) {
		t.Fatalf("got %v, want rejected", err)
	}
	if opens, _ := synth.state(); opens != 1 || len(f.health.all()) != 0 {
		t.Fatal("a rejected open was retried or cooled down")
	}
}

// silentSynth never delivers audio.
type silentSynth struct{}

func (silentSynth) Open(context.Context, func(provider.Synthesis)) (provider.SynthesisStream, error) {
	return silentStream{}, nil
}

type silentStream struct{}

func (silentStream) Write(string, []expression.Placement) (int, error) { return 0, nil }
func (silentStream) Close() error                                      { return nil }

func TestTTSFirstAudioTimeout(t *testing.T) {
	f := newTTSFixture(t, TTSEntry{Entry: Entry{Name: "primary"}, Synth: silentSynth{}})
	c, err := speak(t, f.tts.ForSession("s1"), "Hello.")
	if err != nil {
		t.Fatal(err)
	}
	f.clk.advance(FirstAudio - time.Millisecond)
	select {
	case <-c.done:
		t.Fatal("failed before the first-audio deadline")
	default:
	}
	f.clk.advance(time.Millisecond)
	chunks := c.wait(t)
	if len(chunks) != 1 || !perr.IsClass(chunks[0].Err, perr.Timeout) {
		t.Fatalf("chunks %+v: want one timeout", chunks)
	}
}

func TestTTSFailoverAndPinning(t *testing.T) {
	quota := &perr.Error{Kind: perr.TTS, Provider: "adapter", Class: perr.RateLimited, Status: 429}
	primary := &scriptSynth{closeErr: []error{quota}}
	paid, free := &scriptSynth{}, &scriptSynth{}
	f := newTTSFixture(t,
		TTSEntry{Entry: Entry{Name: "primary"}, Synth: primary},
		TTSEntry{Entry: Entry{Name: "paid", Paid: true}, Synth: paid},
		TTSEntry{Entry: Entry{Name: "free"}, Synth: free})
	early := f.tts.ForSession("s1")
	c, err := speak(t, early, "Hello.")
	if err != nil {
		t.Fatal(err)
	}
	c.wait(t)
	if _, err := speak(t, early, "Again."); !perr.IsClass(err, perr.Exhausted) {
		t.Fatalf("pinned Session got %v, want exhausted", err)
	}
	c, err = speak(t, f.tts.ForSession("s2"), "Hello.")
	if err != nil {
		t.Fatal(err)
	}
	if chunks := c.wait(t); chunks[len(chunks)-1].Err != nil {
		t.Fatalf("new Session failed: %+v", chunks)
	}
	if n, _ := free.state(); n != 1 {
		t.Fatalf("free alternative opened %d times", n)
	}
	if n, _ := paid.state(); n != 0 {
		t.Fatal("the paid alternative was used")
	}
}
