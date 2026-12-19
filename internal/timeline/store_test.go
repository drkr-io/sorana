package timeline

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/testsupport/vclock"
)

func newStore(t *testing.T, opts Options) (*Store, *vclock.Clock) {
	t.Helper()
	clk := vclock.New(vclock.NewTracker())
	if opts.Dir == "" {
		opts.Dir = filepath.Join(t.TempDir(), "timelines")
	}
	opts.OnError = func(err error) { t.Errorf("timeline error: %v", err) }
	s, err := NewStore(opts)
	if err != nil {
		t.Fatal(err)
	}
	return s, clk
}

func files(t *testing.T, dir string) []string {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(dir, "*"+Ext))
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(m)
	return m
}

func TestStorePermissions(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "timelines")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	s, clk := newStore(t, Options{Dir: dir})
	s.Open(clk, "s1", "caller", "en").Close()
	st, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if m := st.Mode().Perm(); m != 0o700 {
		t.Errorf("dir mode %o, want 700", m)
	}
	f := files(t, dir)
	if len(f) != 1 {
		t.Fatalf("files %v, want one", f)
	}
	st, err = os.Stat(f[0])
	if err != nil {
		t.Fatal(err)
	}
	if m := st.Mode().Perm(); m != 0o600 {
		t.Errorf("file mode %o, want 600", m)
	}
}

// TestCap fills a timeline past its cap: the file stays under it, ends
// with the truncation marker, and records nothing after it.
func TestCap(t *testing.T) {
	const maxBytes = 4096
	s, clk := newStore(t, Options{MaxBytes: maxBytes})
	r := s.Open(clk, "s1", "caller", "en")
	trace := r.Trace(nil)
	for range 200 {
		trace("    0ms turn t1 vad stop, end of turn 0.80: endpointed")
		if err := clk.RunFor(10 * time.Millisecond); err != nil {
			t.Fatal(err)
		}
	}
	r.AgentMessage(&soranav1.AgentMessage{SessionId: "s1"})
	r.Close()

	f := files(t, s.Dir())
	st, err := os.Stat(f[0])
	if err != nil {
		t.Fatal(err)
	}
	if st.Size() > maxBytes {
		t.Errorf("timeline is %d bytes, cap %d", st.Size(), maxBytes)
	}
	tl, err := ReadFile(f[0])
	if err != nil {
		t.Fatal(err)
	}
	if !tl.Truncated {
		t.Fatal("timeline not marked truncated")
	}
	last := tl.Events[len(tl.Events)-1]
	if last.Kind != KindTruncated {
		t.Errorf("last event %q, want truncated", last.Kind)
	}
	if n := len(tl.Events); n < 10 || n >= 200 {
		t.Errorf("%d events before truncation", n)
	}
}

// TestRetention keeps the newest DefaultKeep timelines, oldest pruned
// first, and leaves other files alone.
func TestRetention(t *testing.T) {
	s, clk := newStore(t, Options{})
	other := filepath.Join(s.Dir(), "notes.txt")
	if err := os.WriteFile(other, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for i := range DefaultKeep + 5 {
		s.Open(clk, "s"+string(rune('a'+i)), "caller", "").Close()
		if i%2 == 0 {
			// Sessions started in the same instant keep their order too.
			if err := clk.RunFor(time.Second); err != nil {
				t.Fatal(err)
			}
		}
	}
	f := files(t, s.Dir())
	if len(f) != DefaultKeep {
		t.Fatalf("%d timelines kept, want %d", len(f), DefaultKeep)
	}
	for i, p := range f {
		tl, err := ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if want := "s" + string(rune('a'+5+i)); tl.Header.Session != want {
			t.Errorf("kept timeline %d is %s, want %s", i, tl.Header.Session, want)
		}
	}
	if _, err := os.Stat(other); err != nil {
		t.Errorf("unrelated file pruned: %v", err)
	}
}

func TestRedactRestore(t *testing.T) {
	m := &soranav1.EngineMessage{SessionId: "s1", Payload: &soranav1.EngineMessage_DeliveryReport{
		DeliveryReport: &soranav1.DeliveryReport{
			ResponseId: "r1", HeardOffset: 12, HeardPrefix: "Hello there, ", UnheardRemainder: "how are you today?",
		},
	}}
	red, shapes := Redact(m)
	b := red.(*soranav1.EngineMessage).GetDeliveryReport()
	if b.GetHeardPrefix() != "" || b.GetUnheardRemainder() != "" || b.GetResponseId() != "r1" {
		t.Fatalf("redacted %v", b)
	}
	if m.GetDeliveryReport().GetHeardPrefix() == "" {
		t.Fatal("Redact changed its input")
	}
	if want := []Shape{{13, 2}, {18, 4}}; !slices.Equal(shapes, want) {
		t.Fatalf("shapes %v, want %v", shapes, want)
	}
	Restore(red, shapes)
	if p := b.GetHeardPrefix(); ShapeOf(p) != shapes[0] || strings.ContainsAny(p, "Helo") {
		t.Errorf("restored prefix %q", p)
	}
	if u := b.GetUnheardRemainder(); ShapeOf(u) != shapes[1] {
		t.Errorf("restored remainder %q", u)
	}
}

func TestPlaceholderShape(t *testing.T) {
	for _, s := range []string{"", " ", "a", "hello there", "how are you", "  two   spaces ", "ünïcode wörds", "one"} {
		sh := ShapeOf(s)
		if got := ShapeOf(Placeholder(sh)); got != sh {
			t.Errorf("Placeholder(ShapeOf(%q)) has shape %v, want %v", s, got, sh)
		}
	}
}
