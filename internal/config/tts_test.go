package config_test

import (
	"errors"
	"strings"
	"testing"

	"drkr.io/sorana/internal/config"
)

func ttsConfig(tts string) string {
	return strings.Replace(valid, "  tts:\n    kind: fake\n    sample_rate: 24000\n", tts, 1)
}

func TestTTSAdapterConfigs(t *testing.T) {
	c, err := config.Parse([]byte(ttsConfig(`  tts:
    kind: openai
    sample_rate: 24000
    base_url: http://localhost:5005/v1
    model: orpheus
    voice: tara
    api_key: {env: TTS_KEY}
    expressions:
      - {kind: nonverbal, value: laugh, syntax: "<laugh>"}
      - {kind: emotion, syntax: "<|emotion:{value}|>"}
`)))
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Providers.TTS.Expressions; len(got) != 2 || got[1].Syntax != "<|emotion:{value}|>" {
		t.Errorf("expressions = %+v", got)
	}
	if _, err := config.Parse([]byte(ttsConfig(`  tts:
    kind: cartesia
    sample_rate: 16000
    base_url: wss://api.example.com/tts/websocket
    model: sonic
    voice: 0b1f
`))); err != nil {
		t.Fatal(err)
	}
}

func TestInvalidTTSAdapterConfigs(t *testing.T) {
	for _, tc := range []struct {
		name, tts string
		want      []string
	}{
		{
			name: "openai missing fields",
			tts:  "  tts:\n    kind: openai\n    sample_rate: 24000\n",
			want: []string{"providers.tts.base_url: required", "providers.tts.model: required", "providers.tts.voice: required"},
		},
		{
			name: "openai websocket url",
			tts:  "  tts:\n    kind: openai\n    sample_rate: 24000\n    base_url: ws://h/v1\n    model: m\n    voice: v\n",
			want: []string{"providers.tts.base_url: not an absolute http or https URL"},
		},
		{
			name: "cartesia http url",
			tts:  "  tts:\n    kind: cartesia\n    sample_rate: 24000\n    base_url: https://h/tts\n    voice: v\n",
			want: []string{"providers.tts.base_url: not an absolute ws or wss URL"},
		},
		{
			name: "bad expressions",
			tts: `  tts:
    kind: fake
    sample_rate: 24000
    expressions:
      - {kind: grunt, syntax: x}
      - {kind: nonverbal, value: snort, syntax: x}
      - {kind: pause}
      - {kind: style, value: whisper, syntax: a}
      - {kind: style, value: whisper, syntax: b}
`,
			want: []string{
				`providers.tts.expressions[0].kind: unknown kind "grunt"`,
				`providers.tts.expressions[1].value: unknown nonverbal value "snort"`,
				"providers.tts.expressions[2].syntax: required",
				`providers.tts.expressions[4]: duplicate mapping for style "whisper"`,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := config.Parse([]byte(ttsConfig(tc.tts)))
			var ve *config.ValidationError
			if !errors.As(err, &ve) {
				t.Fatalf("err = %v, want a ValidationError", err)
			}
			var got []string
			for _, p := range ve.Problems {
				got = append(got, p.Path+": "+p.Message)
			}
			for _, w := range tc.want {
				found := false
				for _, g := range got {
					found = found || strings.HasPrefix(g, w)
				}
				if !found {
					t.Errorf("missing %q in %q", w, got)
				}
			}
			if len(got) != len(tc.want) {
				t.Errorf("got %d problems %q, want %d", len(got), got, len(tc.want))
			}
		})
	}
}
