package usage

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/clock"
	"drkr.io/sorana/internal/provider/perr"
	"drkr.io/sorana/internal/provider/policy"
)

// testClock is a clock the test sets; Ledgers schedule nothing on it.
type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t
}

func (c *testClock) AfterFunc(time.Duration, func()) clock.Timer { panic("unused") }

// lateDec18 is 23:58 UTC; in UTC+2 it is already December 19.
var lateDec18 = time.Date(2026, 12, 19, 1, 58, 0, 0, time.FixedZone("UTC+2", 2*3600))

func dayOptions(clk clock.Clock, state string) Options {
	return Options{
		Clock:     clk,
		StateFile: state,
		Currency:  "EUR",
		Providers: []Provider{{Kind: perr.ASR, Name: "stt", Price: Price{AudioMinute: 0.01},
			Day: Budget{Audio: 2 * time.Second}}},
		Agent: []Model{{Name: "m1", DayTokens: 10}},
	}
}

func asr(d time.Duration) policy.Event {
	return policy.Event{Kind: perr.ASR, Provider: "stt", Audio: d}
}

func dayBudget(t *testing.T, s *soranav1.UsageSummary) *soranav1.UsageBudget {
	t.Helper()
	for _, b := range s.GetBudgets() {
		if b.GetScope() == soranav1.BudgetScope_BUDGET_SCOPE_DAY && b.GetUnit() == soranav1.BudgetUnit_BUDGET_UNIT_AUDIO_MS {
			return b
		}
	}
	t.Fatalf("no day audio budget in %v", s)
	return nil
}

// The state file keeps the day's totals across a restart, so the day's
// budget stays spent; a new UTC day starts from zero.
func TestDayBudgetSurvivesRestartAndRollsOver(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "usage.json")
	clk := &testClock{now: lateDec18}

	l, err := New(dayOptions(clk, state))
	if err != nil {
		t.Fatal(err)
	}
	a := l.Open("s1")
	if l.Spent("s1", perr.ASR, "stt") {
		t.Fatal("budget spent before any use")
	}
	l.Record("s1", asr(1500*time.Millisecond))
	l.Record("s1", asr(600*time.Millisecond)) // the segment in flight finishes
	if !l.Spent("s2", perr.ASR, "stt") {
		t.Fatal("2.1 s of a 2 s day budget: not spent for another Session")
	}
	a.Close()
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}

	l, err = New(dayOptions(clk, state))
	if err != nil {
		t.Fatal(err)
	}
	if !l.Spent("s3", perr.ASR, "stt") {
		t.Fatal("after a restart the day's budget is no longer spent")
	}
	if b := dayBudget(t, l.Summary()); !b.GetEnforced() || !b.GetExceeded() || b.GetUsed() != 2100 {
		t.Fatalf("day budget after restart %v; want enforced, exceeded, 2100 ms used", b)
	}

	clk.set(lateDec18.Add(3 * time.Minute)) // 00:01 UTC, December 19
	if l.Spent("s3", perr.ASR, "stt") {
		t.Fatal("the budget is still spent on the next UTC day")
	}
	if b := dayBudget(t, l.Summary()); b.GetUsed() != 0 || b.GetExceeded() {
		t.Fatalf("day budget on the new day %v; want nothing used", b)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	got := readState(t, state)
	if got.Day != "2026-12-19" || len(got.Providers) != 0 {
		t.Fatalf("state file after rollover %+v; want an empty 2026-12-19", got)
	}
}

// Without a state file the day's budget is only reported.
func TestDayBudgetReportOnlyWithoutStateFile(t *testing.T) {
	clk := &testClock{now: lateDec18}
	l, err := New(dayOptions(clk, ""))
	if err != nil {
		t.Fatal(err)
	}
	l.Record("", asr(3*time.Second))
	if l.Spent("s1", perr.ASR, "stt") {
		t.Fatal("a day budget without a state file was enforced")
	}
	if b := dayBudget(t, l.Summary()); b.GetEnforced() || !b.GetExceeded() {
		t.Fatalf("day budget %v; want report-only and exceeded", b)
	}
}

// The state file is replaced atomically, readable by its owner only, and
// holds the day's totals.
func TestStateFileWrite(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "usage.json")
	clk := &testClock{now: lateDec18}
	l, err := New(dayOptions(clk, state))
	if err != nil {
		t.Fatal(err)
	}
	a := l.Open("s1")
	l.Record("s1", asr(time.Second))
	l.Record("s1", policy.Event{Kind: perr.ASR, Provider: "stt", Audio: time.Second, Retry: true})
	a.Report(&soranav1.UsageReport{Model: "m1", InputTokens: 7, OutputTokens: 5})
	if err := l.Flush(); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(state)
	if err != nil {
		t.Fatal(err)
	}
	if m := fi.Mode().Perm(); m != 0o600 {
		t.Errorf("state file mode %v; want 0600", m)
	}
	got := readState(t, state)
	want := stateData{Version: 1, Day: "2026-12-18",
		Providers: []stateProvider{{Kind: "asr", Provider: "stt", Requests: 1, Retries: 1, AudioMs: 2000}},
		Agent:     []stateModel{{Model: "m1", InputTokens: 7, OutputTokens: 5}}}
	if gb, _ := json.Marshal(got); string(gb) != mustJSON(t, want) {
		t.Errorf("state file %s; want %s", gb, mustJSON(t, want))
	}
	// Agent tokens over the day's cap are reported, never enforced.
	for _, b := range l.Summary().GetBudgets() {
		if b.GetUnit() == soranav1.BudgetUnit_BUDGET_UNIT_TOKENS && (b.GetEnforced() || !b.GetExceeded()) {
			t.Errorf("token budget %v; want report-only and exceeded", b)
		}
	}
	a.Close()
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Errorf("directory holds %d files; want only the state file, no temporary ones", len(entries))
	}
}

// A state file from an earlier day does not count against today.
func TestStateFileFromAnotherDay(t *testing.T) {
	state := filepath.Join(t.TempDir(), "usage.json")
	old := `{"version":1,"day":"2026-12-17","providers":[{"kind":"asr","provider":"stt","audio_ms":99000}],"agent":[]}`
	if err := os.WriteFile(state, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := New(dayOptions(&testClock{now: lateDec18}, state))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	if l.Spent("s1", perr.ASR, "stt") {
		t.Fatal("yesterday's usage spent today's budget")
	}
}

// A corrupt state file stops startup rather than silently resetting the
// day's budget.
func TestStateFileCorrupt(t *testing.T) {
	state := filepath.Join(t.TempDir(), "usage.json")
	if err := os.WriteFile(state, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(dayOptions(&testClock{now: lateDec18}, state)); err == nil {
		t.Fatal("a corrupt state file was accepted")
	}
}

// A Session's budget is its own: another Session can still use the
// provider, and it no longer applies once the Session ends.
func TestSessionBudgetPerSession(t *testing.T) {
	l, err := New(Options{Clock: &testClock{now: lateDec18},
		Providers: []Provider{{Kind: perr.TTS, Name: "voice", Session: Budget{Characters: 10}}}})
	if err != nil {
		t.Fatal(err)
	}
	a, b := l.Open("a"), l.Open("b")
	l.Record("a", policy.Event{Kind: perr.TTS, Provider: "voice", Chars: 10})
	if !l.Spent("a", perr.TTS, "voice") {
		t.Fatal("Session a's budget is not spent")
	}
	if l.Spent("b", perr.TTS, "voice") {
		t.Fatal("Session a's use spent Session b's budget")
	}
	a.Close()
	b.Close()
	s := l.Summary()
	if p := s.GetProviders(); len(p) != 1 || p[0].GetCharacters() != 10 || p[0].GetRequests() != 1 {
		t.Fatalf("daemon-wide usage %v; want the ended Session's 10 characters", p)
	}
	if s.GetFinal() || s.GetEstimatedCost() != nil {
		t.Fatalf("daemon-wide summary %v; want not final, no estimate without a price table", s)
	}
}

func readState(t *testing.T, path string) stateData {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var s stateData
	if err := json.Unmarshal(b, &s); err != nil {
		t.Fatal(err)
	}
	return s
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
