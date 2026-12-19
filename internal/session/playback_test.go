package session

import (
	"testing"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/provider"
)

// heardResponse builds a Response whose text is orig, cut into segs.
func heardResponse(orig string, segs ...spoken) *response {
	r := &response{segs: segs, written: len(segs)}
	r.text.WriteString(orig)
	return r
}

func TestTextAt(t *testing.T) {
	const (
		interp = soranav1.HeardConfidence_HEARD_CONFIDENCE_INTERPOLATED
		stamp  = soranav1.HeardConfidence_HEARD_CONFIDENCE_TIMESTAMPED
		done   = soranav1.HeardConfidence_HEARD_CONFIDENCE_COMPLETE
	)
	// "**Hi** there, friend. Bye now." spoken as "Hi there, friend." then
	// "Bye now."
	orig := "**Hi** there, friend. Bye now."
	first := func(words []provider.WordMark) spoken {
		return spoken{start: 0, end: 22, text: "Hi there, friend.", samples: 1700, done: true, words: words}
	}
	second := spoken{start: 22, end: 30, text: "Bye now.", samples: 800, done: true}
	marks := []provider.WordMark{{End: 2, Sample: 200}, {End: 9, Sample: 900}, {End: 17, Sample: 1700}}

	for _, tc := range []struct {
		name    string
		r       *response
		samples int
		want    int
		conf    soranav1.HeardConfidence
	}{
		{"nothing heard", heardResponse(orig, first(nil), second), 0, 0, interp},
		{"mid-word rounds down to the previous word, past Markdown", heardResponse(orig, first(nil), second), 700, 6, interp},
		{"timestamps map through Markdown", heardResponse(orig, first(marks), second), 250, 6, stamp},
		{"punctuation stays with its word", heardResponse(orig, first(marks), second), 950, 13, stamp},
		{"first Segment whole", heardResponse(orig, first(nil), second), 1700, 22, interp},
		{"incomplete Segment uses the complete ones' rate", heardResponse(orig, first(nil),
			spoken{start: 22, end: 30, text: "Bye now.", samples: 100}), 1700 + 340, 25, interp},
		{"silent Segment skipped", heardResponse(orig, first(nil), spoken{start: 22, end: 22, silent: true},
			second), 1700 + 400, 25, interp},
		{"all heard, not final", heardResponse(orig, first(nil), second), 2500, 30, interp},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, conf := tc.r.textAt([]rune(orig), tc.samples)
			if got != tc.want || conf != tc.conf {
				t.Fatalf("textAt(%d) = %d %s, want %d %s", tc.samples, got, conf, tc.want, tc.conf)
			}
		})
	}

	r := heardResponse(orig, first(nil), second)
	r.done, r.final = true, true
	if got, conf := r.textAt([]rune(orig), 2500); got != 30 || conf != done {
		t.Fatalf("complete Response: textAt = %d %s, want 30 %s", got, conf, done)
	}
}
