// Package expression defines Expressions: delivery metadata at a point in
// a Response's text that asks the voice for a non-verbal sound, an emotion,
// a style or a pause. Streaming synthesis providers receive them with the
// text they speak and render each in the voice's own syntax or drop it.
package expression

// Kind is the closed list of Expression kinds.
type Kind uint8

const (
	// Nonverbal is a sound: laugh, chuckle, sigh, gasp, groan,
	// yawn, cough or sniffle.
	Nonverbal Kind = iota + 1
	// Emotion asks for an emotion; its value is free.
	Emotion
	// Style asks for a speaking style; its value is free.
	Style
	// Pause asks for a pause.
	Pause
)

// Expression is delivery metadata at a point in a Response's text. It is
// passed through untouched; adapters render or drop it.
type Expression struct {
	// Kind is what the Expression asks for.
	Kind Kind
	// Value is the sound, emotion or style name; empty for a pause.
	Value string
	// Offset is the code-point offset in the original text the
	// Expression sits before.
	Offset int
}

// Placement is an Expression placed in the text of one Write to a
// synthesis stream.
type Placement struct {
	Expression
	// TextOffset is the code-point offset in that Write's text the
	// Expression sits before; it equals the text's length at the end.
	TextOffset int
}
