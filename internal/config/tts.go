package config

import (
	"fmt"
	"net/url"
	"slices"
	"strings"
)

// TTS provider kinds.
const (
	// TTSOpenAI is an OpenAI-compatible /audio/speech endpoint.
	TTSOpenAI = "openai"
	// TTSCartesia is a Cartesia-style WebSocket TTS.
	TTSCartesia = "cartesia"
)

// ExpressionKinds is the closed list of Expression kinds.
var ExpressionKinds = []string{"nonverbal", "emotion", "style", "pause"}

// NonverbalValues is the closed list of nonverbal Expression values.
var NonverbalValues = []string{"laugh", "chuckle", "sigh", "gasp", "groan", "yawn", "cough", "sniffle"}

// ExpressionSyntax maps one Expression kind/value pair to provider syntax.
type ExpressionSyntax struct {
	// Kind is nonverbal, emotion, style or pause.
	Kind string `yaml:"kind"`
	// Value is the Expression's value. Empty matches every value of Kind
	// that no entry names exactly.
	Value string `yaml:"value,omitempty"`
	// Syntax is inserted verbatim where the Expression sits, with
	// "{value}" replaced by the Expression's value, for example "<laugh>"
	// or "<|emotion:{value}|>".
	Syntax string `yaml:"syntax"`
}

func (t TTS) validate(p *problems, at string) {
	switch t.Kind {
	case TTSOpenAI:
		validateBaseURL(p, at+".base_url", t.BaseURL, "http", "https")
		if t.Model == "" {
			p.add(at+".model", "required")
		}
		if t.Voice == "" {
			p.add(at+".voice", "required")
		}
	case TTSCartesia:
		validateBaseURL(p, at+".base_url", t.BaseURL, "ws", "wss")
		if t.Voice == "" {
			p.add(at+".voice", "required")
		}
	}
	type pair struct{ kind, value string }
	seen := map[pair]bool{}
	for i, e := range t.Expressions {
		path := fmt.Sprintf("%s.expressions[%d]", at, i)
		switch {
		case !slices.Contains(ExpressionKinds, e.Kind):
			p.add(path+".kind", fmt.Sprintf("unknown kind %q; one of %s", e.Kind, strings.Join(ExpressionKinds, ", ")))
		case e.Kind == "nonverbal" && e.Value != "" && !slices.Contains(NonverbalValues, e.Value):
			p.add(path+".value", fmt.Sprintf("unknown nonverbal value %q; one of %s", e.Value, strings.Join(NonverbalValues, ", ")))
		case seen[pair{e.Kind, e.Value}]:
			p.add(path, fmt.Sprintf("duplicate mapping for %s %q", e.Kind, e.Value))
		}
		seen[pair{e.Kind, e.Value}] = true
		if e.Syntax == "" {
			p.add(path+".syntax", "required")
		}
	}
}

func validateBaseURL(p *problems, path, raw string, schemes ...string) {
	if raw == "" {
		p.add(path, "required")
		return
	}
	u, err := url.Parse(raw)
	if err != nil || !slices.Contains(schemes, u.Scheme) || u.Host == "" {
		// The URL is not echoed: it may carry a credential.
		p.add(path, fmt.Sprintf("not an absolute %s URL", strings.Join(schemes, " or ")))
	}
}
