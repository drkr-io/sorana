package config_test

import (
	"errors"
	"slices"
	"testing"

	"drkr.io/sorana/internal/config"
)

func TestReactionsConfig(t *testing.T) {
	c, err := config.Parse([]byte(valid + `reactions:
  notices: {greeting: true}
  kinds:
    - id: laugh
      variants:
        - {language: en, band: high, text: "ha ha", file: /srv/laugh.wav}
        - {file: /srv/chuckle.wav}
    - id: notice.greeting
      variants: [{text: "You are talking to an AI assistant."}]
acoustic: {prosody: true}
`))
	if err != nil {
		t.Fatal(err)
	}
	if k := c.Reactions.Kinds; len(k) != 2 || k[0].Variants[0].Band != "high" || !c.Reactions.Notices.Greeting || !c.Acoustic.Prosody {
		t.Errorf("reactions = %+v, acoustic = %+v", c.Reactions, c.Acoustic)
	}
}

func TestInvalidReactionsConfig(t *testing.T) {
	_, err := config.Parse([]byte(valid + `reactions:
  cache_dir: cache
  notices: {sorry: true}
  kinds:
    - id: laugh
      variants:
        - {band: loud, text: ha}
        - {file: laugh.wav}
        - {language: en}
    - id: laugh
      variants: []
    - id: notice.hello
      variants: [{text: hi}]
`))
	var ve *config.ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("err = %v, want a ValidationError", err)
	}
	var got []string
	for _, p := range ve.Problems {
		got = append(got, p.Path)
	}
	want := []string{
		"reactions.cache_dir",
		"reactions.kinds[0].variants[0].band",
		"reactions.kinds[0].variants[1].file",
		"reactions.kinds[0].variants[2]",
		"reactions.kinds[1].id",
		"reactions.kinds[1].variants",
		"reactions.kinds[2].id",
		"reactions.notices.sorry",
	}
	if !slices.Equal(got, want) {
		t.Errorf("problems at %q, want %q", got, want)
	}
}
