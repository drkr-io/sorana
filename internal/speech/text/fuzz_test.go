package text

import (
	"reflect"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"drkr.io/sorana/expression"
)

// FuzzSegmenter checks the offset invariants on arbitrary text, split into
// deltas at arbitrary code points, with Expressions at arbitrary offsets:
//
//   - Segments tile the original text: the first starts at 0, each starts
//     where the previous ended, ranges are non-empty except an
//     Expression-only last Segment, and the last ends at the text's length;
//   - the split never changes the result;
//   - every Expression is attached exactly once, to the Segment whose range
//     holds its offset (the last also takes its end), at a TextOffset
//     inside its Text;
//   - Text is clean: no markup openers, single inner spaces, and something
//     speakable in every Segment but the last.
func FuzzSegmenter(f *testing.F) {
	for _, s := range []string{
		"Sure, I can help you with that. First, open **the settings**.",
		"Dr. Smith met J. R. Tolkien at 3.30 p.m. today. He left.",
		"Napr. Ing. Kováč príde o 10.30 hod. zajtra. Ďakujem.",
		"Am 3. Oktober kommt Hr. Müller, z.B. mit dem Auto.",
		"¡Hola! ¿Cómo está, Sr. García? Muy bien.",
		"你好，我是你的助手。「今天」天气很好！",
		"Great 👍🏽 job 👨‍👩‍👧! cafe\u0301 nai\u0308ve…",
		"# Title\n- [x] one\n1. two\n> three\n```go\n<b>x</b>\n```\n---\n| a | b |",
		"See [the docs](http://x.y) or ![img](a.png)[^1] and `code`.",
		"<laugh> ha <|eot_id|> 3 < 5 > 2 <https://x.y> <me@x.y> \\<b\\>",
		"a<b, c>d *x* _y_ ~~z~~ \\* \\",
	} {
		f.Add(s, []byte{3, 1, 7}, []byte{0, 5, 200}, uint8(4), uint8(0))
		f.Add(s, []byte{1}, []byte{9}, uint8(1), uint8(7))
	}
	f.Fuzz(func(t *testing.T, text string, splits, exprAt []byte, minWords, maxRunes uint8) {
		if !utf8.ValidString(text) {
			t.Skip()
		}
		opts := Options{FirstMinWords: int(minWords % 8), MaxRunes: int(maxRunes)}
		rs := []rune(text)
		total := len(rs)

		// Deltas at the split points; Expressions arrive with the delta
		// that holds their offset (at its end for the last one).
		var deltas []string
		var bounds []int
		at := 0
		for _, b := range splits {
			if at >= total {
				break
			}
			n := min(int(b)%8+1, total-at)
			deltas = append(deltas, string(rs[at:at+n]))
			bounds = append(bounds, at)
			at += n
		}
		if at < total || len(deltas) == 0 {
			deltas = append(deltas, string(rs[at:]))
			bounds = append(bounds, at)
		}
		exprs := make([][]expression.Expression, len(deltas))
		var offsets []int
		for k, b := range exprAt {
			o := int(b)
			if total > 0 {
				o %= total + 1
			} else {
				o = 0
			}
			d := len(bounds) - 1
			for d > 0 && bounds[d] > o {
				d--
			}
			exprs[d] = append(exprs[d], expression.Expression{Kind: expression.Style, Value: string(rune('a' + k%26)), Offset: o})
			offsets = append(offsets, o)
		}

		s := NewSegmenter(opts)
		var got []Segment
		for k, d := range deltas {
			got = append(got, s.Write(d, exprs[k]...)...)
		}
		got = append(got, s.Close()...)

		// Tiling.
		if total == 0 && len(offsets) == 0 {
			if len(got) != 0 {
				t.Fatalf("segments for empty text: %+v", got)
			}
			return
		}
		if len(got) == 0 {
			t.Fatalf("no segments for %q", text)
		}
		end := 0
		for k, sg := range got {
			last := k == len(got)-1
			if sg.Start != end {
				t.Fatalf("segment %d starts at %d, want %d: %+v", k, sg.Start, end, got)
			}
			if sg.End < sg.Start || sg.End == sg.Start && (!last || total != 0) {
				t.Fatalf("segment %d has range [%d, %d): %+v", k, sg.Start, sg.End, got)
			}
			end = sg.End
			checkText(t, sg.Text, last)
		}
		if end != total {
			t.Fatalf("segments end at %d, want %d", end, total)
		}

		// Split invariance, with every Expression written up front.
		var all []expression.Expression
		for _, es := range exprs {
			all = append(all, es...)
		}
		ws := NewSegmenter(opts)
		want := append(ws.Write(text, all...), ws.Close()...)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("split %q:\n got %+v\nwant %+v", deltas, got, want)
		}

		// Expressions.
		attached := 0
		for k, sg := range got {
			last := k == len(got)-1
			prev := 0
			for _, p := range sg.Expressions {
				attached++
				o := p.Offset
				if o < sg.Start || o >= sg.End && !last {
					t.Fatalf("expression at %d in segment [%d, %d)", o, sg.Start, sg.End)
				}
				if p.TextOffset < prev || p.TextOffset > utf8.RuneCountInString(sg.Text) {
					t.Fatalf("expression at text offset %d after %d in %q", p.TextOffset, prev, sg.Text)
				}
				prev = p.TextOffset
			}
		}
		if attached != len(offsets) {
			t.Fatalf("attached %d expressions, wrote %d", attached, len(offsets))
		}
	})
}

func checkText(t *testing.T, text string, last bool) {
	t.Helper()
	if strings.HasPrefix(text, " ") || strings.HasSuffix(text, " ") || strings.Contains(text, "  ") ||
		strings.ContainsAny(text, "\n\t\r") {
		t.Fatalf("unclean whitespace in %q", text)
	}
	rs := []rune(text)
	for k, r := range rs {
		if r != '<' {
			continue
		}
		if k+1 < len(rs) && !unicode.IsSpace(rs[k+1]) && !unicode.IsDigit(rs[k+1]) && rs[k+1] != '=' {
			t.Fatalf("markup opener in %q", text)
		}
	}
	if !last && !strings.ContainsFunc(text, isSpeakable) {
		t.Fatalf("nothing speakable in %q", text)
	}
}
