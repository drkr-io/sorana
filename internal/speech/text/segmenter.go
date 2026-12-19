// Package text turns a Response's streamed agent text into speakable
// Segments for TTS.
//
// Agent text is plain text. A Segmenter normalises Markdown into speakable
// text, strips anything shaped like provider control syntax ("<laugh>",
// "<|emotion:happy|>"), and cuts the result at language-aware sentence and
// clause boundaries: the first Segment as early as a clause boundary
// allows, later ones at sentence ends, all under a maximum length.
//
// Offsets are Unicode code points into the original agent text. Segments
// tile it: the first starts at 0, each starts where the previous ended,
// and the last ends at the text's length. Expressions are zero-width
// delivery metadata at original offsets; each is attached to the Segment
// whose range holds its offset, placed in that Segment's Text.
package text

import (
	"slices"
	"sort"
	"strings"
	"unicode"

	"drkr.io/sorana/expression"
)

// Segment is a run of speakable text cut from the original text.
type Segment struct {
	// Text is speakable plain text: single spaces, no leading or
	// trailing space, no markup. It holds at least one letter or digit,
	// except in the last Segment, which may cover a tail with nothing to
	// speak (even an empty Text): its range still counts as delivered.
	Text string
	// Start and End are the Segment's original code-point range,
	// [Start, End).
	Start, End int
	// Expressions are the Expressions whose Offset falls in [Start, End),
	// in Offset order. The last Segment also takes those at or past its
	// End. An Expression written after its Segment was cut goes to the
	// next Segment, at TextOffset 0.
	Expressions []expression.Placement
}

// Defaults for Options.
const (
	DefaultFirstMinWords = 4
	DefaultMaxRunes      = 250
)

// Options configures a Segmenter.
type Options struct {
	// Language is the Response's BCP 47 language tag, such as "sk" or
	// "de-AT". It selects abbreviations, ordinal rules and the code
	// placeholder; unknown languages use English rules.
	Language string
	// FirstMinWords is the fewest words the first Segment is cut at, at
	// any clause boundary. Zero means DefaultFirstMinWords.
	FirstMinWords int
	// MaxRunes is the normalised length, in code points, past which a
	// Segment is cut at its last clause boundary, else its last space,
	// else between grapheme clusters. Zero means DefaultMaxRunes.
	MaxRunes int
	// CodePlaceholder is spoken in place of a fenced code block. Empty
	// means the language's default.
	CodePlaceholder string
}

// Segmenter cuts one Response's text into Segments as deltas arrive. It
// is not safe for concurrent use.
type Segmenter struct {
	lang     *language
	minWords int
	maxRunes int
	norm     normalizer

	// start is the original offset of the Segment being built from
	// norm.out; total counts the code points written.
	start, total int
	// scan is the index in norm.out up to which boundaries are decided.
	scan int
	// lastClause and lastSpace are candidate cuts for an over-long
	// Segment, 0 for none; firstSpeakable indexes the first letter or
	// digit before scan, -1 for none.
	lastClause, lastSpace int
	firstSpeakable        int
	emitted               bool
	closed                bool
	// exprs are Expressions not yet attached, in Offset order.
	exprs []expression.Expression
}

// NewSegmenter returns a Segmenter for one Response.
func NewSegmenter(opts Options) *Segmenter {
	lang := lookupLanguage(opts.Language)
	s := &Segmenter{lang: lang, minWords: opts.FirstMinWords, maxRunes: opts.MaxRunes, firstSpeakable: -1}
	if s.minWords <= 0 {
		s.minWords = DefaultFirstMinWords
	}
	if s.maxRunes <= 0 {
		s.maxRunes = DefaultMaxRunes
	}
	placeholder := opts.CodePlaceholder
	if placeholder == "" {
		placeholder = lang.code
	}
	s.norm = newNormalizer(placeholder)
	return s
}

// Write appends delta to the text, adds exprs, and returns the Segments
// that are now complete. It panics after Close.
func (s *Segmenter) Write(delta string, exprs ...expression.Expression) []Segment {
	if s.closed {
		panic("text: Write after Close")
	}
	for _, e := range exprs {
		k := sort.Search(len(s.exprs), func(k int) bool { return s.exprs[k].Offset > e.Offset })
		s.exprs = slices.Insert(s.exprs, k, e)
	}
	for _, r := range delta {
		s.norm.in = append(s.norm.in, r)
		s.total++
	}
	s.norm.run(false)
	return s.segment(false)
}

// Close marks the text complete and returns the remaining Segments; the
// last of them ends at the text's length. Later calls return nil.
func (s *Segmenter) Close() []Segment {
	if s.closed {
		return nil
	}
	s.closed = true
	s.norm.run(true)
	return s.segment(true)
}

type boundaryKind uint8

const (
	noBoundary boundaryKind = iota
	clauseBoundary
	sentenceBoundary
	lineBoundary
)

func (s *Segmenter) segment(final bool) []Segment {
	var segs []Segment
	for s.scan < len(s.norm.out) {
		i := s.scan
		if i >= s.maxRunes {
			if c := s.maxCut(i); c > 0 {
				segs = append(segs, s.cut(c, final))
				continue
			}
		}
		kind, c, ok := s.boundary(i, final)
		if !ok {
			break
		}
		switch {
		case kind != noBoundary:
			if s.cuttable(c) {
				if s.eligible(kind, c) {
					segs = append(segs, s.cut(c, final))
					continue
				}
				s.lastClause = c
			}
		case s.norm.out[i] == ' ':
			if i+1 == len(s.norm.out) && !final {
				return segs
			}
			if s.cuttable(i + 1) {
				s.lastSpace = i + 1
			}
		}
		if s.firstSpeakable < 0 && isSpeakable(s.norm.out[i]) {
			s.firstSpeakable = i
		}
		s.scan = i + 1
	}
	if final && (s.start < s.total || len(s.exprs) > 0) {
		segs = append(segs, s.cut(len(s.norm.out), true))
	}
	return segs
}

// boundary decides whether a clause or sentence ends at out[i]. The cut
// it returns is past the punctuation, any closing quotes or brackets and
// the whitespace that follows, so each Segment starts at speakable text.
func (s *Segmenter) boundary(i int, final bool) (boundaryKind, int, bool) {
	out := s.norm.out
	r := out[i]
	j := i + 1
	var kind boundaryKind
	switch {
	case r == '\n':
		kind = lineBoundary
	case strings.ContainsRune("。！？｡．।؟", r):
		kind = sentenceBoundary
		j = skipClosers(out, j)
	case strings.ContainsRune("，、；：،", r):
		kind = clauseBoundary
	case r == '.' || r == '!' || r == '?' || r == '…':
		if j < len(out) && isStop(out[j]) {
			return noBoundary, 0, true
		}
		j = skipClosers(out, j)
		if j < len(out) && !isSpace(out[j]) {
			return noBoundary, 0, true
		}
		kind = sentenceBoundary
	case r == ',' || r == ';' || r == ':':
		if j < len(out) && !isSpace(out[j]) {
			return noBoundary, 0, true
		}
		kind = clauseBoundary
	case r == '—':
		kind = clauseBoundary
	case r == '–' || r == '-':
		if i == 0 || out[i-1] != ' ' || j < len(out) && !isSpace(out[j]) {
			return noBoundary, 0, true
		}
		kind = clauseBoundary
	default:
		return noBoundary, 0, true
	}
	newline := false
	for ; j < len(out) && isSpace(out[j]); j++ {
		newline = newline || out[j] == '\n'
	}
	if j == len(out) && !final {
		return noBoundary, 0, false
	}
	if newline {
		return lineBoundary, j, true
	}
	if (r == '.' || r == '…') && j < len(out) {
		if unicode.IsLower(out[j]) {
			return noBoundary, 0, true
		}
		if r == '.' && (i == 0 || out[i-1] != '.') && s.lang.abbreviation(out, i) {
			return noBoundary, 0, true
		}
	}
	return kind, j, true
}

// eligible reports whether a boundary cuts a Segment: the first at any
// boundary once it has enough words, later ones at sentence and line ends.
func (s *Segmenter) eligible(kind boundaryKind, c int) bool {
	out := s.norm.out[:c]
	if !slices.ContainsFunc(out, isSpeakable) {
		return false
	}
	if !s.emitted {
		return wordCount(out) >= s.minWords
	}
	return kind >= sentenceBoundary
}

// cuttable reports whether a cut before out[c] splits the original text
// into two non-empty ranges.
func (s *Segmenter) cuttable(c int) bool {
	ends := s.norm.ends
	return c > 0 && ends[c-1] > s.start && (c == len(ends) || ends[c] > ends[c-1])
}

// maxCut picks where to cut a Segment that reached the length limit at
// out[i], or returns 0. The cut keeps something speakable before it.
func (s *Segmenter) maxCut(i int) int {
	out, first := s.norm.out, s.firstSpeakable
	if first < 0 {
		return 0
	}
	if s.lastClause > first {
		return s.lastClause
	}
	if s.lastSpace > first {
		return s.lastSpace
	}
	for c := i; c > first; c-- {
		if s.cuttable(c) && !joins(out[c-1], out[c]) {
			return c
		}
	}
	return 0
}

// cut emits out[:c] as a Segment. The last Segment extends to the end of
// the text and takes every remaining Expression.
func (s *Segmenter) cut(c int, final bool) Segment {
	out, ends := s.norm.out[:c], s.norm.ends[:c]
	last := final && c == len(s.norm.out)
	end := s.total
	if !last {
		end = ends[c-1]
	}
	n := len(s.exprs)
	if !last {
		n = sort.Search(n, func(k int) bool { return s.exprs[k].Offset >= end })
	}
	exprs := s.exprs[:n]
	seg := Segment{Start: s.start, End: end}
	if n > 0 {
		seg.Expressions = make([]expression.Placement, 0, n)
	}

	var b strings.Builder
	b.Grow(c)
	size, space, prev := 0, false, rune(0)
	for k, r := range out {
		visible := !isSpace(r)
		for len(exprs) > 0 && exprs[0].Offset < ends[k] {
			at := size
			if visible && space && size > 0 {
				at++
			}
			seg.Expressions = append(seg.Expressions, expression.Placement{Expression: exprs[0], TextOffset: at})
			exprs = exprs[1:]
		}
		if !visible {
			// A line break ends a sentence even when the agent wrote
			// no punctuation, as after a heading or list item.
			if r == '\n' && (unicode.IsLetter(prev) || unicode.IsNumber(prev)) {
				b.WriteByte('.')
				size++
				prev = '.'
			}
			space = true
			continue
		}
		if space && size > 0 {
			b.WriteByte(' ')
			size++
		}
		space = false
		b.WriteRune(r)
		size++
		prev = r
	}
	for _, e := range exprs {
		seg.Expressions = append(seg.Expressions, expression.Placement{Expression: e, TextOffset: size})
	}
	seg.Text = b.String()

	s.exprs = append(s.exprs[:0], s.exprs[n:]...)
	m := copy(s.norm.out, s.norm.out[c:])
	s.norm.out = s.norm.out[:m]
	copy(s.norm.ends, s.norm.ends[c:])
	s.norm.ends = s.norm.ends[:m]
	s.start = end
	s.scan, s.lastClause, s.lastSpace, s.firstSpeakable = 0, 0, 0, -1
	s.emitted = true
	return seg
}

func isSpace(r rune) bool { return r == ' ' || r == '\n' }

func isStop(r rune) bool { return r == '.' || r == '!' || r == '?' || r == '…' }

func isSpeakable(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) }

// skipClosers returns the index past closing quotes and brackets at
// out[j:].
func skipClosers(out []rune, j int) int {
	for j < len(out) && strings.ContainsRune("\"'”’»›)]}」』）】〉》", out[j]) {
		j++
	}
	return j
}

// wordCount counts words; each CJK ideograph or kana counts as one.
func wordCount(rs []rune) int {
	n, in := 0, false
	for k, r := range rs {
		switch {
		case unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana):
			n++
			in = false
		case unicode.IsLetter(r) || unicode.IsNumber(r):
			if !in {
				n++
				in = true
			}
		case unicode.IsMark(r):
		case (r == '\'' || r == '’') && in && k+1 < len(rs) && unicode.IsLetter(rs[k+1]):
		default:
			in = false
		}
	}
	return n
}

// joins reports whether a and b belong to one grapheme cluster, as far as
// a cut must care: combining marks, joiners, variation selectors, emoji
// modifiers and tags.
func joins(a, b rune) bool {
	return unicode.IsMark(b) || a == '\u200d' || b == '\u200d' ||
		b >= 0xfe00 && b <= 0xfe0f || b >= 0xe0100 && b <= 0xe01ef ||
		b >= 0x1f3fb && b <= 0x1f3ff || b >= 0xe0020 && b <= 0xe007f
}
