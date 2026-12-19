package config_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"drkr.io/sorana/internal/config"
)

func TestUsageConfig(t *testing.T) {
	c, err := config.Parse([]byte(valid + `usage:
  currency: EUR
  state_file: /var/lib/sorana/usage.json
  providers:
    - kind: asr
      provider: fake
      price: {audio_minute: 0.006}
      session_budget: {audio: 10m, cost: 0.5}
      day_budget: {audio: 2h}
    - kind: tts
      provider: fake
      price: {million_characters: 15}
      day_budget: {characters: 1000000}
  agent:
    - model: m1
      price: {million_input_tokens: 3, million_output_tokens: 15}
      day_tokens: 2000000
`))
	if err != nil {
		t.Fatal(err)
	}
	u := c.Usage
	if u.Providers[0].SessionBudget.Audio != 10*time.Minute || u.Providers[1].Price.MillionCharacters != 15 ||
		u.Agent[0].Price.Output != 15 || u.Agent[0].DayTokens != 2000000 {
		t.Errorf("usage = %+v", u)
	}
}

func TestInvalidUsageConfigs(t *testing.T) {
	for _, tc := range []struct {
		name, usage string
		want        []string
	}{
		{
			name: "prices without currency",
			usage: `  providers:
    - {kind: tts, provider: fake, price: {million_characters: 15}}
`,
			want: []string{"usage.currency: required with prices"},
		},
		{
			name: "unknown provider and units",
			usage: `  currency: eur
  state_file: usage.json
  providers:
    - {kind: asr, provider: whisper}
    - {kind: tts, provider: fake, session_budget: {audio: 1m, cost: 1}}
    - {kind: asr, provider: fake, day_budget: {characters: 5}, price: {request: -1}}
    - {kind: tts, provider: fake}
    - {kind: video, provider: fake}
  agent:
    - {model: ""}
`,
			want: []string{
				`usage.state_file: "usage.json" is not an absolute path`,
				`usage.currency: "eur" is not an ISO 4217 code`,
				`usage.providers[0].provider: no asr provider named "whisper"`,
				"usage.providers[1].session_budget.audio: applies to asr",
				"usage.providers[1].session_budget.cost: needs a price",
				"usage.providers[2].price: prices must not be negative",
				"usage.providers[2].day_budget.characters: applies to tts",
				`usage.providers[3].provider: duplicate entry for tts provider "fake"`,
				`usage.providers[4].kind: "video"; use asr or tts`,
				"usage.agent[0].model: required",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := config.Parse([]byte(valid + "usage:\n" + tc.usage))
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
