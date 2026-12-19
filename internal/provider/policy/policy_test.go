package policy

import (
	"sync"
	"testing"
	"time"

	"drkr.io/sorana/internal/clock"
	"drkr.io/sorana/internal/provider/perr"
	"go.uber.org/goleak"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

// manualClock fires timers only when advanced.
type manualClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*manualTimer
}

type manualTimer struct {
	c    *manualClock
	at   time.Time
	f    func()
	live bool
}

func newClock() *manualClock { return &manualClock{now: time.Unix(1_700_000_000, 0)} }

func (c *manualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *manualClock) AfterFunc(d time.Duration, f func()) clock.Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &manualTimer{c: c, at: c.now.Add(d), f: f, live: true}
	c.timers = append(c.timers, t)
	return t
}

func (t *manualTimer) Stop() bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	was := t.live
	t.live = false
	return was
}

func (t *manualTimer) Reset(d time.Duration) bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	was := t.live
	t.at, t.live = t.c.now.Add(d), true
	return was
}

// advance moves the time on by d and runs the timers then due.
func (c *manualClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	var due []func()
	for _, t := range c.timers {
		if t.live && !t.at.After(c.now) {
			t.live = false
			due = append(due, t.f)
		}
	}
	c.mu.Unlock()
	for _, f := range due {
		f()
	}
}

// meter records requests and reports a budget spent once set.
type meter struct {
	mu     sync.Mutex
	events []Event
	spent  bool
}

func (m *meter) Record(_ string, e Event) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.events = append(m.events, e)
}

func (m *meter) Spent(string, perr.Kind, string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.spent
}

func (m *meter) recorded() []Event {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]Event(nil), m.events...)
}

// healthLog collects health events.
type healthLog struct {
	mu     sync.Mutex
	events []Health
}

func (h *healthLog) add(e Health) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.events = append(h.events, e)
}

func (h *healthLog) all() []Health {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]Health(nil), h.events...)
}

func TestPick(t *testing.T) {
	m := NewMonitor(newClock(), 0, nil)
	entries := []Entry{{Name: "a"}, {Name: "paid", Paid: true}, {Name: "b"}}
	if i := pick(m, perr.ASR, entries); i != 0 {
		t.Fatalf("picked %d with all healthy", i)
	}
	m.Exhaust(perr.ASR, "a")
	if i := pick(m, perr.ASR, entries); i != 2 {
		t.Fatalf("picked %d, want the free alternative", i)
	}
	if i := pick(m, perr.TTS, entries); i != 0 {
		t.Fatalf("an exhausted ASR moved the TTS pick to %d", i)
	}
	m.Exhaust(perr.ASR, "b")
	if i := pick(m, perr.ASR, entries); i != 0 {
		t.Fatalf("picked %d with every free provider exhausted, want the primary", i)
	}
	if i := pick(m, perr.ASR, []Entry{{Name: "a", Paid: true}}); i != 0 {
		t.Fatalf("a paid primary was not picked")
	}
}

func TestMonitorCooldown(t *testing.T) {
	clk := newClock()
	var h healthLog
	m := NewMonitor(clk, 30*time.Second, h.add)
	m.Exhaust(perr.TTS, "cartesia")
	m.Exhaust(perr.TTS, "cartesia")
	if !m.Exhausted(perr.TTS, "cartesia") {
		t.Fatal("not exhausted")
	}
	clk.advance(29 * time.Second)
	if !m.Exhausted(perr.TTS, "cartesia") {
		t.Fatal("recovered before the cooldown ended")
	}
	clk.advance(time.Second)
	if m.Exhausted(perr.TTS, "cartesia") {
		t.Fatal("still exhausted after the cooldown")
	}
	want := []Health{
		{Kind: perr.TTS, Provider: "cartesia", Exhausted: true, Cooldown: 30 * time.Second},
		{Kind: perr.TTS, Provider: "cartesia"},
	}
	got := h.all()
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("health %+v, want %+v", got, want)
	}
}

func TestBatchDeadline(t *testing.T) {
	if d := BatchDeadline(10 * time.Second); d != 10*time.Second {
		t.Fatalf("deadline %v for 10 s of audio", d)
	}
}
