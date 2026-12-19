package text

import (
	"strings"
	"unicode"
)

// Lookahead bounds. A construct still open after this many code points is
// not that construct, so buffered input stays bounded and every decision
// depends only on the text, never on how it was split into deltas.
const (
	maxTagRunes      = 256
	maxLinkTextRunes = 512
	maxLinkDestRunes = 2048
	maxCodeSpanRunes = 512
	maxLinePrefix    = 256
	maxFenceIndent   = 16
	maxMarkerRun     = 64
)

const asciiPunct = "!\"#$%&'()*+,-./:;<=>?@[\\]^_`{|}~"

// normalizer turns agent text into speakable plain text, one code point at
// a time. Each output rune records the original code-point offset just
// past the input it came from, so offsets survive normalisation.
//
// Output is plain runes with whitespace reduced to ' ' and '\n'. Markdown
// markers are dropped, links keep their text, fenced code becomes a
// placeholder, and anything shaped like provider markup (<tag>, <|tag|>)
// is stripped. A '<' or '>' survives only before whitespace, a digit or
// '=', where no markup syntax can start.
type normalizer struct {
	// in is input not yet consumed; pos is the original offset of in[0].
	in  []rune
	pos int
	// prev is the last consumed input rune.
	prev rune

	lineStart bool
	// skipLine drops input up to the next newline (link reference
	// definitions).
	skipLine bool

	// fence is the open code fence's character, 0 outside fenced code.
	fence          rune
	fenceLen       int
	fenceLineStart bool

	// linkClose is the original offset of the open inline link's ']',
	// or -1; input from there up to linkEnd (its destination) is dropped.
	linkClose int
	linkEnd   int

	placeholder []rune

	out  []rune
	ends []int
}

func newNormalizer(placeholder string) normalizer {
	return normalizer{prev: ' ', lineStart: true, linkClose: -1, placeholder: []rune(placeholder)}
}

func (n *normalizer) emit(r rune, end int) {
	n.out = append(n.out, r)
	n.ends = append(n.ends, end)
}

// literal emits an ordinary text rune.
func (n *normalizer) literal(r rune, end int) {
	switch {
	case unicode.IsSpace(r):
		n.emit(' ', end)
	case unicode.IsControl(r):
	default:
		n.emit(r, end)
	}
}

// verbatim emits a rune from code or an autolink: everything is kept
// except characters that could form markup.
func (n *normalizer) verbatim(r rune, end int) {
	switch r {
	case '<', '>':
	case '|':
		n.emit(' ', end)
	default:
		n.literal(r, end)
	}
}

// run consumes as much input as can be decided. With final set, the input
// is complete and everything is consumed.
func (n *normalizer) run(final bool) {
	i := 0
	for i < len(n.in) {
		k := n.step(i, final)
		if k == 0 {
			break
		}
		n.prev = n.in[i+k-1]
		i += k
	}
	n.pos += i
	n.in = n.in[:copy(n.in, n.in[i:])]
	if final && n.fence != 0 {
		n.emitPlaceholder(n.pos)
		n.fence = 0
	}
}

// step consumes the construct at in[i] and returns its length, or 0 when
// more input is needed to decide.
func (n *normalizer) step(i int, final bool) int {
	in := n.in
	at := n.pos + i
	if n.fence != 0 {
		return n.fenced(i, final)
	}
	if n.skipLine {
		j := i
		for j < len(in) && in[j] != '\n' {
			j++
		}
		if j < len(in) {
			n.skipLine = false
		}
		if j > i {
			return j - i
		}
	}
	if n.linkClose >= 0 {
		if at == n.linkClose {
			k := n.linkEnd - at
			n.linkClose = -1
			return k
		}
		if at > n.linkClose {
			n.linkClose = -1
		}
	}
	if n.lineStart {
		k, ok := n.lineMarker(i, final)
		if !ok {
			return 0
		}
		if k > 0 {
			return k
		}
		n.lineStart = false
	}
	switch r := in[i]; r {
	case '\n':
		n.emit('\n', at+1)
		n.lineStart = true
		return 1
	case '\\':
		return n.escape(i, final)
	case '*', '_', '~':
		return n.emphasis(i, final)
	case '`':
		return n.codeSpan(i, final)
	case '<':
		return n.openAngle(i, final)
	case '>':
		return n.closeAngle(i, final)
	case '|':
		n.emit(' ', at+1)
		return 1
	case '[':
		return n.bracket(i, i, final)
	case '!':
		if i+1 == len(in) {
			if !final {
				return 0
			}
		} else if in[i+1] == '[' {
			return n.bracket(i, i+1, final)
		}
	}
	n.literal(in[i], at+1)
	return 1
}

// lineMarker consumes block markers at the start of a line: headings,
// list bullets and numbers, task boxes, blockquotes, rules, table
// separators, link reference definitions and code fences. It returns 0
// when the line has none, and false when more input is needed.
func (n *normalizer) lineMarker(i int, final bool) (int, bool) {
	in := n.in
	j := i
	for j < len(in) && (in[j] == ' ' || in[j] == '\t') {
		j++
		if j-i >= maxLinePrefix {
			return 0, true
		}
	}
	if j == len(in) {
		return 0, final
	}
	switch c := in[j]; {
	case c == '`' || c == '~':
		e := j
		for e < len(in) && in[e] == c {
			e++
		}
		if e == len(in) && !final {
			return 0, false
		}
		if e-j < 3 {
			return 0, true
		}
		n.fence, n.fenceLen, n.fenceLineStart = c, e-j, false
		n.lineStart = false
		return e - i, true
	case c == '#':
		e := j
		for e < len(in) && in[e] == '#' && e-j <= 6 {
			e++
		}
		if e == len(in) && !final {
			return 0, false
		}
		if e-j > 6 || e < len(in) && in[e] != ' ' && in[e] != '\t' && in[e] != '\n' {
			return 0, true
		}
		if e < len(in) && in[e] != '\n' {
			e++
		}
		n.lineStart = false
		return e - i, true
	case c == '>':
		e := j + 1
		if e == len(in) {
			if !final {
				return 0, false
			}
		} else if in[e] == ' ' {
			e++
		}
		return e - i, true
	case c == '[':
		e := j + 1
		for {
			if e-j >= maxLinkTextRunes {
				return 0, true
			}
			if e == len(in) {
				return 0, final
			}
			if in[e] == '\n' || in[e] == '[' {
				return 0, true
			}
			if in[e] == ']' {
				break
			}
			e++
		}
		if e+1 == len(in) {
			return 0, final
		}
		if in[e+1] != ':' {
			return 0, true
		}
		n.skipLine = true
		n.lineStart = false
		return e + 2 - i, true
	case c >= '0' && c <= '9':
		e := j
		for e < len(in) && in[e] >= '0' && in[e] <= '9' && e-j <= 9 {
			e++
		}
		if e+1 >= len(in) {
			return 0, final
		}
		if e-j > 9 || in[e] != '.' && in[e] != ')' || in[e+1] != ' ' && in[e+1] != '\t' {
			return 0, true
		}
		n.lineStart = false
		return e + 2 - i, true
	case strings.ContainsRune("-*_=|:+", c):
		e, rule, ok := n.ruleLine(j, final)
		if !ok {
			return 0, false
		}
		if rule {
			n.lineStart = false
			return e - i, true
		}
		if c != '-' && c != '*' && c != '+' {
			return 0, true
		}
		if j+1 == len(in) {
			return 0, final
		}
		if in[j+1] != ' ' && in[j+1] != '\t' {
			return 0, true
		}
		e = j + 2
		box, ok := n.taskBox(e, final)
		if !ok {
			return 0, false
		}
		n.lineStart = false
		return e + box - i, true
	}
	return 0, true
}

// ruleLine reports whether the line from in[j] is a thematic break, a
// setext underline or a table separator, and where it ends (before the
// newline).
func (n *normalizer) ruleLine(j int, final bool) (end int, rule, ok bool) {
	in := n.in
	var dash, star, under, eq, pipe int
	e := j
	for ; ; e++ {
		if e-j >= maxLinePrefix {
			return 0, false, true
		}
		if e == len(in) {
			if !final {
				return 0, false, false
			}
			break
		}
		switch in[e] {
		case '\n':
		case '-':
			dash++
			continue
		case '*':
			star++
			continue
		case '_':
			under++
			continue
		case '=':
			eq++
			continue
		case '|':
			pipe++
			continue
		case ':', ' ', '\t':
			continue
		default:
			return 0, false, true
		}
		break
	}
	hr := func(c, a, b int) bool { return c >= 3 && a == 0 && b == 0 && eq == 0 && pipe == 0 }
	colon := strings.ContainsRune(string(in[j:e]), ':')
	switch {
	case !colon && (hr(dash, star, under) || hr(star, dash, under) || hr(under, dash, star)):
	case !colon && eq >= 3 && dash+star+under+pipe == 0:
	case pipe > 0 && dash > 0 && star+under+eq == 0:
	default:
		return 0, false, true
	}
	return e, true, true
}

// taskBox returns the length of a "[ ] " or "[x] " task box at in[j], or 0.
func (n *normalizer) taskBox(j int, final bool) (int, bool) {
	in := n.in
	for k := range 4 {
		if j+k == len(in) {
			return 0, final
		}
		r := in[j+k]
		var match bool
		switch k {
		case 0:
			match = r == '['
		case 1:
			match = r == ' ' || r == 'x' || r == 'X'
		case 2:
			match = r == ']'
		case 3:
			match = r == ' ' || r == '\t'
		}
		if !match {
			return 0, true
		}
	}
	return 4, true
}

// fenced consumes code inside a fence, and emits the placeholder at the
// closing fence.
func (n *normalizer) fenced(i int, final bool) int {
	in := n.in
	if !n.fenceLineStart {
		j := i
		for j < len(in) && in[j] != '\n' {
			j++
		}
		if j < len(in) {
			n.fenceLineStart = true
			return j + 1 - i
		}
		return j - i
	}
	j := i
	for j < len(in) && (in[j] == ' ' || in[j] == '\t') && j-i < maxFenceIndent {
		j++
	}
	if j == len(in) {
		if !final {
			return 0
		}
		return j - i
	}
	e := j
	for e < len(in) && in[e] == n.fence {
		e++
	}
	if e == len(in) && !final {
		return 0
	}
	if e-j >= n.fenceLen {
		n.emitPlaceholder(n.pos + e)
		n.fence = 0
		return e - i
	}
	n.fenceLineStart = false
	return n.fenced(i, final)
}

func (n *normalizer) emitPlaceholder(end int) {
	for _, r := range n.placeholder {
		n.emit(r, end)
	}
}

func (n *normalizer) escape(i int, final bool) int {
	in := n.in
	if i+1 == len(in) {
		if !final {
			return 0
		}
		return 1
	}
	switch nx := in[i+1]; {
	case nx == '<' || nx == '>':
		return 2
	case nx == '|':
		n.emit(' ', n.pos+i+2)
		return 2
	case strings.ContainsRune(asciiPunct, nx):
		n.emit(nx, n.pos+i+2)
		return 2
	}
	return 1
}

// emphasis drops runs of '*', '_' and '~' used as emphasis or
// strikethrough, and keeps them where they are text: "2 * 3", "5*3",
// "snake_case", "~5".
func (n *normalizer) emphasis(i int, final bool) int {
	in := n.in
	c := in[i]
	j := i
	for j < len(in) && in[j] == c && j-i < maxMarkerRun {
		j++
	}
	if j == len(in) && !final {
		return 0
	}
	next := ' '
	if j < len(in) {
		next = in[j]
	}
	prev, run := n.prev, j-i
	var keep bool
	switch c {
	case '~':
		keep = run == 1
	case '*':
		keep = unicode.IsSpace(prev) && unicode.IsSpace(next) ||
			run == 1 && unicode.IsDigit(prev) && unicode.IsDigit(next)
	case '_':
		keep = unicode.IsSpace(prev) && unicode.IsSpace(next) || isWordRune(prev) && isWordRune(next)
	}
	if keep {
		for k := i; k < j; k++ {
			n.emit(c, n.pos+k+1)
		}
	}
	return run
}

// codeSpan keeps an inline code span's content and drops its backticks.
// Unmatched backticks are dropped.
func (n *normalizer) codeSpan(i int, final bool) int {
	in := n.in
	j := i
	for j < len(in) && in[j] == '`' {
		j++
	}
	if j == len(in) && !final {
		return 0
	}
	run := j - i
	for k := j; ; {
		if k-j >= maxCodeSpanRunes {
			return run
		}
		if k == len(in) {
			if !final {
				return 0
			}
			return run
		}
		switch in[k] {
		case '\n':
			return run
		case '`':
			e := k
			for e < len(in) && in[e] == '`' {
				e++
			}
			if e == len(in) && !final {
				return 0
			}
			if e-k == run {
				for p := j; p < k; p++ {
					n.verbatim(in[p], n.pos+p+1)
				}
				return e - i
			}
			k = e
			continue
		}
		k++
	}
}

// openAngle strips "<tag ...>" and "<|token|>" markup, keeps an autolink's
// address, and keeps '<' only before whitespace, a digit or '='. Any other
// '<' is dropped, so none reaches the output where it could open markup.
func (n *normalizer) openAngle(i int, final bool) int {
	in := n.in
	if i+1 == len(in) {
		if !final {
			return 0
		}
		return 1
	}
	switch nx := in[i+1]; {
	case nx == '|':
		for j := i + 2; ; j++ {
			if j-i >= maxTagRunes {
				return 2
			}
			if j+1 >= len(in) {
				if !final {
					return 0
				}
				return 2
			}
			if in[j] == '\n' {
				return 2
			}
			if in[j] == '|' && in[j+1] == '>' {
				return j + 2 - i
			}
		}
	case unicode.IsLetter(nx) || nx == '/' || nx == '!' || nx == '?':
		// A tag name, then '>', '/' or whitespace before its attributes.
		j := i + 1
		if !unicode.IsLetter(nx) {
			j++
		}
		for j < len(in) && j-i < maxTagRunes && isTagNameRune(in[j]) {
			j++
		}
		if j-i >= maxTagRunes {
			return 1
		}
		if j == len(in) {
			if !final {
				return 0
			}
			return 1
		}
		if r := in[j]; r == '\n' || r != '>' && r != '/' && !unicode.IsSpace(r) {
			return 1
		}
		for ; ; j++ {
			if j-i >= maxTagRunes {
				return 1
			}
			if j == len(in) {
				if !final {
					return 0
				}
				return 1
			}
			switch in[j] {
			case '\n', '<':
				return 1
			case '>':
				if autolink(in[i+1 : j]) {
					for p := i + 1; p < j; p++ {
						n.verbatim(in[p], n.pos+p+1)
					}
				}
				return j + 1 - i
			}
		}
	case unicode.IsSpace(nx) || unicode.IsDigit(nx) || nx == '=':
		n.emit('<', n.pos+i+1)
	}
	return 1
}

// closeAngle keeps a stray '>' only before whitespace, a digit or '='.
func (n *normalizer) closeAngle(i int, final bool) int {
	in := n.in
	if i+1 == len(in) {
		if !final {
			return 0
		}
		return 1
	}
	if nx := in[i+1]; unicode.IsSpace(nx) || unicode.IsDigit(nx) || nx == '=' {
		n.emit('>', n.pos+i+1)
	}
	return 1
}

// autolink reports whether the inside of <...> is a URL or an e-mail
// address.
func autolink(rs []rune) bool {
	for _, r := range rs {
		if unicode.IsSpace(r) {
			return false
		}
	}
	s := string(rs)
	return strings.Contains(s, "://") || strings.HasPrefix(s, "mailto:") || strings.Contains(s, "@")
}

type linkKind uint8

const (
	linkNone linkKind = iota
	linkMore
	linkFootnote
	linkFull
)

// bracket handles '[' at in[lb], which an image's '!' at in[i] may
// precede. A link or image keeps its text and drops its destination; a
// footnote reference is dropped. Any other bracket is text.
func (n *normalizer) bracket(i, lb int, final bool) int {
	kind, cl, end := n.scanLink(lb, final)
	switch kind {
	case linkMore:
		return 0
	case linkFootnote:
		return end - i
	case linkFull:
		n.linkClose, n.linkEnd = n.pos+cl, n.pos+end
		return lb + 1 - i
	}
	n.literal(n.in[i], n.pos+i+1)
	return 1
}

// scanLink parses "[text](dest)", "[text][ref]" or "[^note]" at in[lb]. It
// returns the index of the text's ']' and the index past the construct.
func (n *normalizer) scanLink(lb int, final bool) (kind linkKind, cl, end int) {
	in := n.in
	j, depth := lb+1, 0
	for ; ; j++ {
		if j-lb >= maxLinkTextRunes {
			return linkNone, 0, 0
		}
		if j == len(in) {
			if !final {
				return linkMore, 0, 0
			}
			return linkNone, 0, 0
		}
		r := in[j]
		if r == '\n' {
			return linkNone, 0, 0
		}
		if r == '[' {
			depth++
		} else if r == ']' {
			if depth == 0 {
				break
			}
			depth--
		}
	}
	cl = j
	if cl > lb+1 && in[lb+1] == '^' {
		return linkFootnote, cl, cl + 1
	}
	if cl+1 == len(in) {
		if !final {
			return linkMore, 0, 0
		}
		return linkNone, 0, 0
	}
	var open, shut rune
	switch in[cl+1] {
	case '(':
		open, shut = '(', ')'
	case '[':
		open, shut = '[', ']'
	default:
		return linkNone, 0, 0
	}
	depth = 0
	for j = cl + 2; ; j++ {
		if j-cl >= maxLinkDestRunes {
			return linkNone, 0, 0
		}
		if j == len(in) {
			if !final {
				return linkMore, 0, 0
			}
			return linkNone, 0, 0
		}
		switch in[j] {
		case '\n':
			return linkNone, 0, 0
		case open:
			depth++
		case shut:
			if depth == 0 {
				return linkFull, cl, j + 1
			}
			depth--
		}
	}
}

func isTagNameRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune("-_:.@", r)
}

func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r)
}
