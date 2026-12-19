package usage

import (
	"path/filepath"
	"testing"

	soranav1 "drkr.io/sorana/api/sorana/v1"
)

// The day's Draft cap is enforced with a state file and survives a
// restart; the Session's counts reach its usage.summary.
func TestDraftDayCap(t *testing.T) {
	state := filepath.Join(t.TempDir(), "usage.json")
	clk := &testClock{now: lateDec18}
	opts := func() Options {
		o := dayOptions(clk, state)
		o.Drafts = DraftBudget{Session: DraftLimits{Drafts: 5}, Day: DraftLimits{Discarded: 2}}
		return o
	}
	l, err := New(opts())
	if err != nil {
		t.Fatal(err)
	}
	a := l.Open("s1")
	a.DraftOffered()
	a.DraftConfirmed()
	a.DraftOffered()
	a.DraftDiscarded()
	if a.DraftsSpent() {
		t.Fatal("one discarded Draft of 2 spent the day's cap")
	}
	a.DraftOffered()
	a.DraftDiscarded()
	if !a.DraftsSpent() {
		t.Fatal("two discarded Drafts of 2 did not spend the day's cap")
	}
	s := a.Summary(true)
	if sp := s.GetSpeculation(); sp.GetDraftsOffered() != 3 || sp.GetDraftsConfirmed() != 1 || sp.GetDraftsDiscarded() != 2 {
		t.Fatalf("speculation usage %v; want 3 offered, 1 confirmed, 2 discarded", sp)
	}
	var session *soranav1.UsageBudget
	for _, b := range s.GetBudgets() {
		if b.GetUnit() == soranav1.BudgetUnit_BUDGET_UNIT_DRAFTS {
			session = b
		}
	}
	if session.GetScope() != soranav1.BudgetScope_BUDGET_SCOPE_SESSION || session.GetUsed() != 3 || session.GetLimit() != 5 || session.GetExceeded() {
		t.Fatalf("session draft budget %v; want 3 of 5", session)
	}
	a.Close()
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}

	l, err = New(opts())
	if err != nil {
		t.Fatal(err)
	}
	if !l.Open("s2").DraftsSpent() {
		t.Fatal("after a restart the day's Draft cap is no longer spent")
	}
	if l.Open("s3").Summary(false).GetSpeculation() != nil {
		t.Fatal("a Session that offered no Draft reports speculation usage")
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
}

// Without a state file the day's Draft cap only reports.
func TestDraftDayCapReportOnly(t *testing.T) {
	o := dayOptions(&testClock{now: lateDec18}, "")
	o.Drafts.Day.Drafts = 1
	l, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	a := l.Open("s1")
	a.DraftOffered()
	if a.DraftsSpent() {
		t.Fatal("a day Draft cap without a state file was enforced")
	}
}
