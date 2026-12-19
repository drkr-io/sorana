// Package tts holds the TTS provider adapters: an OpenAI-compatible
// /audio/speech client and a Cartesia-style WebSocket client.
//
// Both speak text verbatim: what they send is the agent's text with
// provider syntax stripped, plus the syntax that Expressions map to. They
// never add instructions or prompts that could make a provider rewrite
// the text.
package tts

import (
	"strings"
	"unicode"

	"drkr.io/sorana/expression"
	"drkr.io/sorana/internal/config"
)

// ExpressionSyntax maps one Expression kind/value pair to provider syntax.
type ExpressionSyntax struct {
	Kind expression.Kind
	// Value is the Expression's value; empty matches every value of Kind
	// that no entry names exactly.
	Value string
	// Syntax is inserted where the Expression sits, with "{value}"
	// replaced by the Expression's value.
	Syntax string
}

// Mapping renders Expressions in one voice's syntax. The zero Mapping
// supports none.
type Mapping struct {
	exact map[mappingKey]string
	any   map[expression.Kind]string
}

type mappingKey struct {
	kind  expression.Kind
	value string
}

// NewMapping builds a Mapping from entries. A later entry for the same
// pair replaces an earlier one.
func NewMapping(entries []ExpressionSyntax) Mapping {
	m := Mapping{exact: map[mappingKey]string{}, any: map[expression.Kind]string{}}
	for _, e := range entries {
		if e.Value == "" {
			m.any[e.Kind] = e.Syntax
		} else {
			m.exact[mappingKey{e.Kind, e.Value}] = e.Syntax
		}
	}
	return m
}

var configKinds = map[string]expression.Kind{
	"nonverbal": expression.Nonverbal,
	"emotion":   expression.Emotion,
	"style":     expression.Style,
	"pause":     expression.Pause,
}

// mappingFromConfig builds the Mapping of a validated config.
func mappingFromConfig(entries []config.ExpressionSyntax) Mapping {
	es := make([]ExpressionSyntax, len(entries))
	for i, e := range entries {
		es[i] = ExpressionSyntax{Kind: configKinds[e.Kind], Value: e.Value, Syntax: e.Syntax}
	}
	return NewMapping(es)
}

// maxValueRunes bounds an Expression value substituted into syntax.
const maxValueRunes = 64

// syntax returns e's provider syntax, or false when the voice does not
// support e. A value that could break out of the syntax it is placed in
// is unsupported.
func (m Mapping) syntax(e expression.Expression) (string, bool) {
	if s, ok := m.exact[mappingKey{e.Kind, e.Value}]; ok {
		return strings.ReplaceAll(s, "{value}", e.Value), true
	}
	s, ok := m.any[e.Kind]
	if !ok {
		return "", false
	}
	if strings.Contains(s, "{value}") {
		if !safeValue(e.Value) {
			return "", false
		}
		s = strings.ReplaceAll(s, "{value}", e.Value)
	}
	return s, true
}

// safeValue reports whether v holds only letters, digits, spaces, '-'
// and '_', and is short.
func safeValue(v string) bool {
	n := 0
	for _, r := range v {
		n++
		if n > maxValueRunes {
			return false
		}
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != ' ' && r != '-' && r != '_' {
			return false
		}
	}
	return true
}

// isSyntax reports whether r opens or closes provider syntax: Orpheus and
// Higgs tags ("<laugh>", "<|emotion:…|>"), SSML-like tags, bracketed
// sounds ("[laughter]") and Kokoro pronunciation links ("[word](/…/)").
// None of these formats has an escape, so such runes are stripped.
func isSyntax(r rune) bool {
	return r == '<' || r == '>' || r == '[' || r == ']'
}

func isWord(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

// render returns the provider input for one Write: s with provider syntax
// stripped and each supported Expression's syntax inserted at its
// TextOffset, and the number of Expressions dropped. A stripped rune
// becomes a space where it separated two words, or a word and syntax.
func render(s string, exprs []expression.Placement, m Mapping) (string, int) {
	var b strings.Builder
	b.Grow(len(s))
	dropped, j := 0, 0
	// gap is set after a stripped rune, until the next output; prev is
	// the last text rune written.
	gap := false
	var prev rune
	separate := func(next rune) {
		if gap && isWord(prev) && isWord(next) {
			b.WriteByte(' ')
		}
		gap = false
	}
	place := func(upTo int) {
		for ; j < len(exprs) && exprs[j].TextOffset <= upTo; j++ {
			if syn, ok := m.syntax(exprs[j].Expression); ok {
				separate('x')
				b.WriteString(syn)
				prev = 0
			} else {
				dropped++
			}
		}
	}
	i := 0
	for _, r := range s {
		place(i)
		i++
		if isSyntax(r) {
			gap = true
			continue
		}
		separate(r)
		b.WriteRune(r)
		prev = r
	}
	place(int(^uint(0) >> 1))
	return b.String(), dropped
}
