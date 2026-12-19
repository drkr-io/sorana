package tts

import (
	"testing"

	"drkr.io/sorana/expression"
)

func at(kind expression.Kind, value string, offset int) expression.Placement {
	return expression.Placement{Expression: expression.Expression{Kind: kind, Value: value}, TextOffset: offset}
}

func TestRender(t *testing.T) {
	orpheus := NewMapping([]ExpressionSyntax{
		{Kind: expression.Nonverbal, Value: "laugh", Syntax: "<laugh> "},
		{Kind: expression.Nonverbal, Value: "sigh", Syntax: "<sigh> "},
		{Kind: expression.Emotion, Syntax: "<|emotion:{value}|>"},
		{Kind: expression.Emotion, Value: "neutral", Syntax: ""},
		{Kind: expression.Pause, Syntax: "... "},
	})
	for _, tc := range []struct {
		name        string
		text        string
		exprs       []expression.Placement
		want        string
		wantDropped int
	}{
		{name: "plain", text: "Hello there.", want: "Hello there."},
		{
			name: "nonverbal and emotion",
			text: "That is funny. Anyway.",
			exprs: []expression.Placement{
				at(expression.Emotion, "happy", 0),
				at(expression.Nonverbal, "laugh", 15),
			},
			want: "<|emotion:happy|>That is funny. <laugh> Anyway.",
		},
		{
			name:  "exact entry beats wildcard",
			text:  "Ok.",
			exprs: []expression.Placement{at(expression.Emotion, "neutral", 0)},
			want:  "Ok.",
		},
		{
			name: "unsupported dropped and counted",
			text: "Hmm. Fine.",
			exprs: []expression.Placement{
				at(expression.Nonverbal, "yawn", 0),
				at(expression.Style, "whisper", 5),
				at(expression.Pause, "", 5),
			},
			want:        "Hmm. ... Fine.",
			wantDropped: 2,
		},
		{
			name:        "unsafe free value cannot break out of the syntax",
			text:        "Hi.",
			exprs:       []expression.Placement{at(expression.Emotion, "x|><laugh", 0)},
			want:        "Hi.",
			wantDropped: 1,
		},
		{
			name:  "at the end",
			text:  "Oh well.",
			exprs: []expression.Placement{at(expression.Nonverbal, "sigh", 8), at(expression.Nonverbal, "laugh", 99)},
			want:  "Oh well.<sigh> <laugh> ",
		},
		{
			name: "provider syntax in text is stripped",
			text: "Say <laugh> or <|emotion:sad|> or [laughter] or [Kokoro](/kˈOkəɹO/), a<b>c.",
			want: "Say laugh or |emotion:sad| or laughter or Kokoro(/kˈOkəɹO/), a b c.",
		},
		{
			name:  "expression placed where syntax was stripped",
			text:  "a<b",
			exprs: []expression.Placement{at(expression.Pause, "", 2)},
			want:  "a ... b",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, dropped := render(tc.text, tc.exprs, orpheus)
			if got != tc.want || dropped != tc.wantDropped {
				t.Errorf("render = %q, %d dropped; want %q, %d", got, dropped, tc.want, tc.wantDropped)
			}
		})
	}
}

func TestZeroMappingDropsEverything(t *testing.T) {
	got, dropped := render("Hi.", []expression.Placement{at(expression.Nonverbal, "laugh", 0), at(expression.Pause, "", 3)}, Mapping{})
	if got != "Hi." || dropped != 2 {
		t.Errorf("render = %q, %d dropped; want %q, 2", got, dropped, "Hi.")
	}
}
