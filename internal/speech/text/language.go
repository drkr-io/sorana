package text

import (
	"strings"
	"unicode"
)

// language holds the segmentation rules that differ between languages.
// Rules shared by all languages (decimals, initials, multilingual and CJK
// punctuation, the lowercase-continuation check) live in the segmenter.
type language struct {
	// abbrevs are lowercase abbreviations without their final dot, such
	// as "dr" or "z.b". Only abbreviations that are routinely followed by
	// a capitalised word belong here; a lowercase next word already
	// keeps a sentence going.
	abbrevs map[string]struct{}
	// ordinalDot reports that a number followed by a dot is an ordinal
	// ("am 3. Oktober"), not a sentence end.
	ordinalDot bool
	// code is spoken in place of a fenced code block.
	code string
}

func words(ws ...string) map[string]struct{} {
	m := make(map[string]struct{}, len(ws))
	for _, w := range ws {
		m[w] = struct{}{}
	}
	return m
}

var languages = map[string]*language{
	"en": {
		abbrevs: words("mr", "mrs", "ms", "mx", "dr", "prof", "sr", "jr", "st", "mt",
			"vs", "cf", "approx", "dept", "est", "fig", "vol", "gen", "gov", "lt",
			"col", "sgt", "capt", "rev", "inc", "ltd", "co", "corp",
			"jan", "feb", "mar", "apr", "jun", "jul", "aug", "sep", "sept", "oct", "nov", "dec"),
		code: "code block",
	},
	"sk": {
		abbrevs: words("p", "pí", "sl", "dr", "ing", "mgr", "bc", "mudr", "judr", "rndr",
			"phdr", "paeddr", "mvdr", "doc", "prof", "phd", "csc", "drsc", "napr", "tzv",
			"resp", "č", "str", "sv", "ul", "nám", "hod", "min", "ods", "písm", "ca", "cca"),
		code: "blok kódu",
	},
	"de": {
		abbrevs: words("dr", "prof", "hr", "fr", "nr", "str", "ca", "bzw", "vgl", "ggf",
			"evtl", "inkl", "bspw", "sog", "zzgl", "abs", "jh", "mio", "mrd", "st", "dipl", "ing"),
		ordinalDot: true,
		code:       "Codeblock",
	},
	"es": {
		abbrevs: words("sr", "sra", "srta", "dr", "dra", "dña", "ud", "uds", "lic", "ing",
			"prof", "aprox", "núm", "pág", "av", "avda", "gral", "vs"),
		code: "bloque de código",
	},
}

// lookupLanguage returns the rules for a BCP 47 tag's primary subtag,
// falling back to English.
func lookupLanguage(tag string) *language {
	if i := strings.IndexAny(tag, "-_"); i >= 0 {
		tag = tag[:i]
	}
	if l, ok := languages[strings.ToLower(tag)]; ok {
		return l
	}
	return languages["en"]
}

// abbreviation reports whether the dot at out[i] ends an abbreviation, an
// initial or (where the language uses them) an ordinal number.
func (l *language) abbreviation(out []rune, i int) bool {
	j := i
	for j > 0 && (unicode.IsLetter(out[j-1]) || out[j-1] == '.') {
		j--
	}
	if j == i {
		if !l.ordinalDot {
			return false
		}
		for j > 0 && unicode.IsDigit(out[j-1]) {
			j--
		}
		return j < i && (j == 0 || !unicode.IsLetter(out[j-1]) && !unicode.IsDigit(out[j-1]))
	}
	if j > 0 && unicode.IsDigit(out[j-1]) {
		return false
	}
	token := string(out[j:i])
	// Initials and dotted short forms: "J.", "J.R.R.", "e.g.", "z.B.".
	parts := strings.Split(token, ".")
	initials := true
	for _, p := range parts {
		if len([]rune(p)) != 1 {
			initials = false
			break
		}
	}
	if initials && (len(parts) > 1 || unicode.IsUpper([]rune(token)[0])) {
		return true
	}
	_, ok := l.abbrevs[strings.ToLower(token)]
	return ok
}
