package timeline_test

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"drkr.io/sorana/internal/testsupport/replay"
	"drkr.io/sorana/internal/timeline"
)

var (
	quoted = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)
	hash   = regexp.MustCompile(` sha256=[0-9a-f]+`)
	// offsets are the code-point offsets a Delivery report snaps to word
	// and sentence boundaries, and the TTS audio discarded, which counts
	// the audio of Segments cut at sentence ends.
	offsets = regexp.MustCompile(`\b(submitted|synthesised|published|heard)=\d+|heard \d+ of|heard_prefix=<\d+> unheard=<\d+>|\[tts/[^\]]*?discarded_ms=\d+`)
	digits  = regexp.MustCompile(`\d+`)
)

// shaped lists the scenarios whose logs depend on where words and
// sentences end in Response text, which a timeline does not keep: a
// Response cut mid-text reports offsets snapped to word boundaries, and
// TTS Segments are cut at sentence ends, so the synthesised audio of an
// interrupted Response is attributed to other Segments. Their logs match
// once those offsets and the TTS audio discarded are masked and, where
// Segment cuts move a decision line within its instant, once each
// instant's lines are sorted.
var shaped = map[string]bool{
	"interruption": false, "bargein": false, "timestamps": false, "words": false,
	"flush": false, "pause": false, "hangup": false, "pause_cap": false,
	"agent_hangup": false, "detach": false, "usage_discarded": false,
	"shutdown": false, "shutdown_long_goodbye": false,
	"expressions": true,
}

// maskShaped masks Delivery-report offsets and, if sortInstants, sorts
// the lines of each instant.
func maskShaped(log string, sortInstants bool) string {
	log = offsets.ReplaceAllStringFunc(log, func(s string) string { return digits.ReplaceAllString(s, "N") })
	if !sortInstants {
		return log
	}
	instant := func(l string) string { at, _, _ := strings.Cut(strings.TrimSpace(l), " "); return at }
	lines := strings.Split(log, "\n")
	for i := 0; i < len(lines); {
		j := i + 1
		for j < len(lines) && instant(lines[j]) == instant(lines[i]) {
			j++
		}
		slices.Sort(lines[i:j])
		i = j
	}
	return strings.Join(lines, "\n")
}

// modText replaces every quoted text in an event log by its length in
// code points, and drops audio hashes: a timeline keeps neither.
func modText(t *testing.T, log string) string {
	t.Helper()
	log = hash.ReplaceAllString(log, "")
	return quoted.ReplaceAllStringFunc(log, func(q string) string {
		s, err := strconv.Unquote(q)
		if err != nil {
			t.Fatalf("unquote %s: %v", q, err)
		}
		return "<" + strconv.Itoa(utf8.RuneCountInString(s)) + ">"
	})
}

// connection is Echo with the Agent's connection lost while the user
// speaks and, after steps, changed again.
func connection(steps ...replay.ConnectionStep) func() replay.Scenario {
	return func() replay.Scenario {
		s := replay.Echo()
		s.Connection = append([]replay.ConnectionStep{{At: 1500 * time.Millisecond, Event: timeline.ConnectionLost}}, steps...)
		return s
	}
}

// TestReplayRecorded records each scripted Seam A scenario, and Echo
// with the Agent's connection lost and resumed or gone, replays the
// recording through the harness and expects the same event log, modulo
// text and audio hashes.
func TestReplayRecorded(t *testing.T) {
	scenarios := append(replay.Scenarios(),
		replay.Named{Name: "agent_resumed", New: connection(replay.ConnectionStep{At: 3 * time.Second, Event: timeline.ConnectionResumed})},
		replay.Named{Name: "agent_gone", New: connection(replay.ConnectionStep{At: 2 * time.Second, Event: timeline.ConnectionGone})},
	)
	for _, n := range scenarios {
		t.Run(n.Name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "timelines")
			store, err := timeline.NewStore(timeline.Options{Dir: dir})
			if err != nil {
				t.Fatal(err)
			}
			orig := n.New()
			orig.Timelines = store
			want, err := replay.Run(orig)
			if err != nil {
				t.Fatal(err)
			}

			files, err := filepath.Glob(filepath.Join(dir, "*"+timeline.Ext))
			if err != nil || len(files) != 1 {
				t.Fatalf("timelines %v, %v; want one", files, err)
			}
			raw, err := os.ReadFile(files[0])
			if err != nil {
				t.Fatal(err)
			}
			texts := slices.Clone(orig.Transcripts)
			for _, tr := range orig.Stream {
				texts = append(texts, tr.Text)
			}
			for _, st := range orig.Script {
				texts = append(texts, st.Msg.GetResponseDelta().GetText())
			}
			for _, s := range texts {
				if strings.Contains(s, " ") && strings.Contains(string(raw), s) {
					t.Errorf("timeline contains text %q", s)
				}
			}
			tl, err := timeline.Read(strings.NewReader(string(raw)))
			if err != nil {
				t.Fatal(err)
			}

			s, err := replay.FromTimeline(tl)
			if err != nil {
				t.Fatal(err)
			}
			s.TurnTaking, s.Scheduling, s.Reactions, s.Prosody, s.Usage = orig.TurnTaking, orig.Scheduling, orig.Reactions, orig.Prosody, orig.Usage
			s.Speculation = orig.Speculation
			got, err := replay.Run(s)
			if err != nil {
				t.Fatal(err)
			}
			w, g := modText(t, want), modText(t, got)
			if sortInstants, ok := shaped[n.Name]; ok {
				w, g = maskShaped(w, sortInstants), maskShaped(g, sortInstants)
			}
			if g != w {
				t.Errorf("replayed log differs\n--- recorded\n%s\n--- replayed\n%s", w, g)
			}
		})
	}
}
