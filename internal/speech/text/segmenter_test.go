package text

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"drkr.io/sorana/expression"
)

// feed writes deltas in order, then closes.
func feed(opts Options, deltas ...string) []Segment {
	s := NewSegmenter(opts)
	var segs []Segment
	for _, d := range deltas {
		segs = append(segs, s.Write(d)...)
	}
	return append(segs, s.Close()...)
}

// runes splits text into one delta per code point.
func runes(text string) []string {
	var ds []string
	for _, r := range text {
		ds = append(ds, string(r))
	}
	return ds
}

// checkStreaming fails unless feeding text one code point at a time gives
// the same Segments as feeding it whole.
func checkStreaming(t *testing.T, opts Options, text string, want []Segment) {
	t.Helper()
	if got := feed(opts, runes(text)...); !reflect.DeepEqual(got, want) {
		t.Errorf("code point at a time:\n got %+v\nwant %+v", got, want)
	}
}

// whole never cuts, so the single Segment shows the normalised text.
var whole = Options{FirstMinWords: 1 << 30, MaxRunes: 1 << 30}

func TestNormalise(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{"strong", "Hello **world**!", "Hello world!"},
		{"emphasis", "This is *very* _important_.", "This is very important."},
		{"strikethrough", "~~old~~ new, ~5 left", "old new, ~5 left"},
		{"literal stars and underscores", "snake_case, 2*3 and a * b", "snake_case, 2*3 and a * b"},
		{"link", "See [the docs](https://example.com/a_(b)) now.", "See the docs now."},
		{"emphasised link text", "Go [**here**](x) now", "Go here now"},
		{"reference link", "Read [the guide][g] first.", "Read the guide first."},
		{"reference definition", "Intro\n[g]: https://example.com \"Guide\"\nOutro", "Intro. Outro"},
		{"image", "![a cat](cat.png) sleeps", "a cat sleeps"},
		{"footnote", "True[^1] enough", "True enough"},
		{"bracket text", "Option [1] wins", "Option [1] wins"},
		{"inline code", "Run `go test` or ``a`b`` first.", "Run go test or a`b first."},
		{"code markup", "Use `<div>` here", "Use div here"},
		{"fenced code", "Before:\n```go\nfmt.Println(\"<b>\")\n```\nAfter.", "Before: code block. After."},
		{"tilde fence unclosed", "Look\n~~~\nrm -rf /", "Look. code block"},
		{"heading", "# Title\n## Sub\nBody text", "Title. Sub. Body text"},
		{"hashtag", "#go rocks", "#go rocks"},
		{"bullets", "- one\n- two\n* three\n+ four", "one. two. three. four"},
		{"nested bullets", "- one\n  - two", "one. two"},
		{"ordered", "1. first\n2) second\n2024 was good", "first. second. 2024 was good"},
		{"tasks", "- [x] done\n- [ ] todo", "done. todo"},
		{"blockquote", "> quoted\n> > nested", "quoted. nested"},
		{"thematic break", "a\n\n---\n\nb\n* * *\nc", "a. b. c"},
		{"table", "| a | b |\n|---|:-:|\n| 1 | 2 |", "a b. 1 2"},
		{"punctuated lines", "Done!\nNext?", "Done! Next?"},
		{"escapes", `\*not italic\* and \# and \\`, `*not italic* and # and \`},
		{"tags", "Laugh <laugh> now<|eot_id|>, <emotion value=\"happy\"/>ok", "Laugh now, ok"},
		{"html", "<b>bold</b> text<br/>", "bold text"},
		{"escaped tag", `\<laugh\>`, "laugh"},
		{"unclosed special token", "a <|im_end b", "a im_end b"},
		{"comparisons", "3 < 5 and 7 > 2, x <= y", "3 < 5 and 7 > 2, x <= y"},
		{"stray brackets", "a<b, c>d, x->y", "ab, cd, x-y"},
		{"autolink", "Mail <me@example.com> or <https://example.com>", "Mail me@example.com or https://example.com"},
		{"emoji", "Great 👍🏽 job 👨‍👩‍👧", "Great 👍🏽 job 👨‍👩‍👧"},
		{"combining", "cafe\u0301 **nai\u0308ve**", "cafe\u0301 nai\u0308ve"},
		{"whitespace", "  a\t\tb \r\n\n  c  ", "a b. c"},
		{"controls", "a\x00b\x1bc", "abc"},
		{"markup only", "**  **\n---\n", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := feed(whole, tt.in)
			if len(got) != 1 {
				t.Fatalf("got %d segments, want 1: %+v", len(got), got)
			}
			if got[0].Text != tt.want {
				t.Errorf("Text = %q, want %q", got[0].Text, tt.want)
			}
			if n := utf8.RuneCountInString(tt.in); got[0].Start != 0 || got[0].End != n {
				t.Errorf("range = [%d, %d), want [0, %d)", got[0].Start, got[0].End, n)
			}
			checkStreaming(t, whole, tt.in, got)
		})
	}
}

// seg is a Segment without Expressions, for compact tables.
type seg struct {
	text       string
	start, end int
}

func (s seg) String() string { return fmt.Sprintf("{%q %d %d}", s.text, s.start, s.end) }

func plain(segs []Segment) []seg {
	out := make([]seg, len(segs))
	for i, s := range segs {
		out[i] = seg{s.Text, s.Start, s.End}
	}
	return out
}

func TestSegment(t *testing.T) {
	tests := []struct {
		name string
		opts Options
		in   string
		want []seg
	}{
		{
			name: "first segment at a sentence once it has four words",
			in:   "Sure, I can help you with that. First, open the settings. Then restart.",
			want: []seg{
				{"Sure, I can help you with that.", 0, 32},
				{"First, open the settings.", 32, 58},
				{"Then restart.", 58, 71},
			},
		},
		{
			name: "first segment at a clause",
			in:   "Well, I think that the answer, as far as I know, is yes.",
			want: []seg{
				{"Well, I think that the answer,", 0, 31},
				{"as far as I know, is yes.", 31, 56},
			},
		},
		{
			name: "short text",
			in:   "Yes.",
			want: []seg{{"Yes.", 0, 4}},
		},
		{
			name: "abbreviations, decimals and initials",
			in:   "Dr. Smith met J. R. Tolkien at 3.30 p.m. today. He left.",
			want: []seg{
				{"Dr. Smith met J. R. Tolkien at 3.30 p.m. today.", 0, 48},
				{"He left.", 48, 56},
			},
		},
		{
			name: "dotted abbreviation before a capital",
			in:   "Bring a tool, e.g. Hammers. Then go.",
			want: []seg{
				{"Bring a tool, e.g. Hammers.", 0, 28},
				{"Then go.", 28, 36},
			},
		},
		{
			name: "ellipsis",
			in:   "Well... maybe not. I wonder… What now?",
			want: []seg{
				{"Well... maybe not. I wonder…", 0, 29},
				{"What now?", 29, 38},
			},
		},
		{
			name: "closing quotes",
			in:   `He said "stop it now." Then he left.`,
			want: []seg{
				{`He said "stop it now."`, 0, 23},
				{"Then he left.", 23, 36},
			},
		},
		{
			name: "Slovak",
			opts: Options{Language: "sk-SK"},
			in:   "Dobrý deň, pán Novák. Napr. Ing. Kováč príde o 10.30 hod. zajtra. Ďakujem.",
			want: []seg{
				{"Dobrý deň, pán Novák.", 0, 22},
				{"Napr. Ing. Kováč príde o 10.30 hod. zajtra.", 22, 66},
				{"Ďakujem.", 66, 74},
			},
		},
		{
			name: "German ordinals and abbreviations",
			opts: Options{Language: "de"},
			in:   "Am 3. Oktober kommt Hr. Müller, z.B. mit dem Auto. Danke!",
			want: []seg{
				{"Am 3. Oktober kommt Hr. Müller,", 0, 32},
				{"z.B. mit dem Auto.", 32, 51},
				{"Danke!", 51, 57},
			},
		},
		{
			name: "the same text under English rules",
			in:   "Am 3. Oktober kommt Hr. Müller, z.B. mit dem Auto. Danke!",
			want: []seg{
				{"Am 3. Oktober kommt Hr.", 0, 24},
				{"Müller, z.B. mit dem Auto.", 24, 51},
				{"Danke!", 51, 57},
			},
		},
		{
			name: "Spanish",
			opts: Options{Language: "es"},
			in:   "¡Hola! ¿Cómo está, Sr. García? Muy bien, gracias.",
			want: []seg{
				{"¡Hola! ¿Cómo está, Sr. García?", 0, 31},
				{"Muy bien, gracias.", 31, 49},
			},
		},
		{
			name: "Chinese",
			opts: Options{Language: "zh"},
			in:   "你好，我是你的助手。今天天气很好！",
			want: []seg{
				{"你好，我是你的助手。", 0, 10},
				{"今天天气很好！", 10, 17},
			},
		},
		{
			name: "Japanese with closing brackets",
			opts: Options{Language: "ja"},
			in:   "「こんにちは。」元気ですか？",
			want: []seg{
				{"「こんにちは。」", 0, 8},
				{"元気ですか？", 8, 14},
			},
		},
		{
			name: "emoji",
			in:   "Great job 🎉! You did it 👍🏽. Bye.",
			want: []seg{
				{"Great job 🎉! You did it 👍🏽.", 0, 28},
				{"Bye.", 28, 32},
			},
		},
		{
			name: "dash clause",
			in:   "This is the plan — we go now. Okay.",
			want: []seg{
				{"This is the plan —", 0, 19},
				{"we go now.", 19, 30},
				{"Okay.", 30, 35},
			},
		},
		{
			name: "lines and list items",
			in:   "Here are the options:\n- red\n- blue\n\nPick one.",
			want: []seg{
				{"Here are the options:", 0, 22},
				{"red.", 22, 28},
				{"blue.", 28, 36},
				{"Pick one.", 36, 45},
			},
		},
		{
			name: "offsets through markup",
			in:   "**Hello** there, [my friend](http://x.y). How are you?",
			want: []seg{
				{"Hello there, my friend.", 0, 42},
				{"How are you?", 42, 54},
			},
		},
		{
			name: "trailing markup joins the last segment",
			in:   "It is done now.\n\n---\n",
			want: []seg{{"It is done now.", 0, 21}},
		},
		{
			name: "unspeakable tail",
			in:   "It is done now. 🎉",
			want: []seg{
				{"It is done now.", 0, 16},
				{"🎉", 16, 17},
			},
		},
		{
			name: "length limit at spaces",
			opts: Options{MaxRunes: 20},
			in:   "one two three four five six seven eight nine ten",
			want: []seg{
				{"one two three four", 0, 19},
				{"five six seven", 19, 34},
				{"eight nine ten", 34, 48},
			},
		},
		{
			name: "length limit at the last clause",
			opts: Options{MaxRunes: 30},
			in:   "First things first, then the rest of it follows on",
			want: []seg{
				{"First things first,", 0, 20},
				{"then the rest of it follows on", 20, 50},
			},
		},
		{
			name: "length limit between combining marks",
			opts: Options{MaxRunes: 5},
			in:   "e\u0301e\u0301e\u0301e\u0301",
			want: []seg{
				{"e\u0301e\u0301", 0, 4},
				{"e\u0301e\u0301", 4, 8},
			},
		},
		{
			name: "length limit around an emoji sequence",
			opts: Options{MaxRunes: 4},
			in:   "ab👨‍👩‍👧cd",
			want: []seg{
				{"ab", 0, 2},
				{"👨‍👩‍👧c", 2, 8},
				{"d", 8, 9},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := feed(tt.opts, tt.in)
			if !reflect.DeepEqual(plain(got), tt.want) {
				t.Errorf("got  %v\nwant %v", plain(got), tt.want)
			}
			checkStreaming(t, tt.opts, tt.in, got)
		})
	}
}

func TestSegmentStreamingSplits(t *testing.T) {
	// Deltas split inside markup, tags, abbreviations and multi-code-point
	// characters cut and map exactly like the whole text.
	text := "**Dr.** Nová said: <laugh>it costs 3.5 €, e.g. `x`! [Read](u) 👍🏽\n- Done. ¿Sí?"
	want := feed(Options{Language: "sk"}, text)
	for _, deltas := range [][]string{
		{"**Dr", ".** Nová said: <la", "ugh>it costs 3", ".5 €, e", ".g. `", "x`! [Re", "ad](u", ") 👍", "🏽\n", "- Done", ". ¿Sí?"},
		{"*", "*Dr.*", "* Nová said: <", "laugh", ">it costs 3.5 €, e.g. `x`", "! [Read]", "(u) 👍🏽", "\n-", " Done. ¿Sí?"},
	} {
		if strings.Join(deltas, "") != text {
			t.Fatalf("deltas do not join to the text: %q", deltas)
		}
		if got := feed(Options{Language: "sk"}, deltas...); !reflect.DeepEqual(got, want) {
			t.Errorf("deltas %q:\n got %+v\nwant %+v", deltas, got, want)
		}
	}
	if got := plain(want); !reflect.DeepEqual(got, []seg{
		{"Dr. Nová said: it costs 3.5 €,", 0, 42},
		{"e.g. x!", 42, 52},
		{"Read 👍🏽", 52, 65},
		{"Done.", 65, 73},
		{"¿Sí?", 73, 77},
	}) {
		t.Errorf("got %v", got)
	}
}

func TestSegmentEmitsEarly(t *testing.T) {
	s := NewSegmenter(Options{})
	if got := s.Write("Sure, I can do that"); got != nil {
		t.Fatalf("segment before a boundary: %+v", got)
	}
	if got := s.Write(","); got != nil {
		t.Fatalf("segment before the boundary's whitespace: %+v", got)
	}
	got := s.Write(" and")
	if want := []seg{{"Sure, I can do that,", 0, 21}}; !reflect.DeepEqual(plain(got), want) {
		t.Fatalf("got %v, want %v", plain(got), want)
	}
	if got := s.Write(" more. Then"); !reflect.DeepEqual(plain(got), []seg{{"and more.", 21, 31}}) {
		t.Fatalf("got %v", plain(got))
	}
	if got := s.Close(); !reflect.DeepEqual(plain(got), []seg{{"Then", 31, 35}}) {
		t.Fatalf("got %v", plain(got))
	}
}

func pl(e expression.Expression, textOffset int) expression.Placement {
	return expression.Placement{Expression: e, TextOffset: textOffset}
}

func TestExpressions(t *testing.T) {
	laugh := expression.Expression{Kind: expression.Nonverbal, Value: "laugh"}
	at := func(e expression.Expression, offset int) expression.Expression { e.Offset = offset; return e }
	pause := expression.Expression{Kind: expression.Pause}
	happy := expression.Expression{Kind: expression.Emotion, Value: "happy"}

	s := NewSegmenter(Options{})
	// "That is **really** funny. " is 26 code points; "funny." ends at 25.
	got := s.Write("That is **really** funny. Any", at(happy, 0), at(laugh, 25), at(pause, 26), at(happy, 8))
	got = append(got, s.Write("way, let's go.", at(laugh, 43))...)
	// Written after its Segment was cut: goes to the next one.
	got = append(got, s.Write("", at(pause, 3))...)
	got = append(got, s.Close()...)

	want := []Segment{
		{Text: "That is really funny.", Start: 0, End: 26, Expressions: []expression.Placement{
			pl(at(happy, 0), 0), pl(at(happy, 8), 8), pl(at(laugh, 25), 21),
		}},
		{Text: "Anyway, let's go.", Start: 26, End: 43, Expressions: []expression.Placement{
			pl(at(pause, 3), 0), pl(at(pause, 26), 0), pl(at(laugh, 43), 17),
		}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}

func TestExpressionAtTheEnd(t *testing.T) {
	sigh := expression.Expression{Kind: expression.Nonverbal, Value: "sigh", Offset: 21}
	s := NewSegmenter(Options{})
	if got := s.Write("That was a long day.\n", sigh); got != nil {
		t.Fatalf("segment before the text after the line break: %+v", got)
	}
	want := []Segment{
		{Text: "That was a long day.", Start: 0, End: 21, Expressions: []expression.Placement{pl(sigh, 20)}},
	}
	if got := s.Close(); !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}

func TestExpressionsWithoutText(t *testing.T) {
	pause := expression.Expression{Kind: expression.Pause}
	s := NewSegmenter(Options{})
	s.Write("", pause)
	want := []Segment{{Expressions: []expression.Placement{pl(pause, 0)}}}
	if got := s.Close(); !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}
