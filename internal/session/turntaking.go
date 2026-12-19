package session

import (
	"strings"
	"time"

	"drkr.io/sorana/audio"
)

// TurnTaking holds the turn-taking settings. Zero fields take the defaults,
// which are benchmark starting points taken from LiveKit's defaults and the
// Smart Turn README.
type TurnTaking struct {
	// VADStop is the silence after speech that ends a segment and runs the
	// turn detector. Default 300 ms.
	VADStop time.Duration
	// EndOfTurn is the turn-detector score above which a Turn commits at
	// its VAD stop. Default 0.5.
	EndOfTurn float32
	// Hesitation is the silence after which a Turn commits whatever its
	// score. Default 2 s.
	Hesitation time.Duration
	// FinalInterruption is how much speech during playback makes an
	// interruption final and starts a Turn; shorter speech is a user
	// backchannel. Default 500 ms.
	FinalInterruption time.Duration
	// InterruptionWords is how many words in a streaming ASR's partial
	// transcript of speech during playback make the interruption final
	// before FinalInterruption is reached. Batch ASR counts duration only.
	// Default 2.
	InterruptionWords int
	// FalseInterruption is how long playback stays ducked and paused,
	// from the onset of speech during playback, when no Turn starts; then
	// the volume is restored and the same Generation resumes. Default
	// 2 s.
	FalseInterruption time.Duration
	// HoldCap bounds a turn.hold, measured from the hold. Default 10 s.
	HoldCap time.Duration
	// Language is the Session language when the call sets none. Default
	// "en".
	Language string
	// SmartTurnLanguages lists the languages the turn detector is used
	// for, matched on their primary subtag. Turns in other languages commit
	// on the hesitation timeout or the provider hint. Nil means
	// DefaultSmartTurnLanguages.
	SmartTurnLanguages []string
}

// DefaultSmartTurnLanguages are the 23 languages the Smart Turn v3 README
// lists, as primary subtags; Norwegian is listed under no, nb and nn.
// Slovak and Czech are not among them.
var DefaultSmartTurnLanguages = []string{
	"ar", "bn", "zh", "da", "nl", "de", "en", "fi", "fr", "hi", "id", "it",
	"ja", "ko", "mr", "no", "nb", "nn", "pl", "pt", "ru", "es", "tr", "uk", "vi",
}

func (tt TurnTaking) withDefaults() TurnTaking {
	if tt.VADStop <= 0 {
		tt.VADStop = 300 * time.Millisecond
	}
	if tt.EndOfTurn <= 0 {
		tt.EndOfTurn = 0.5
	}
	if tt.Hesitation <= 0 {
		tt.Hesitation = 2 * time.Second
	}
	if tt.FinalInterruption <= 0 {
		tt.FinalInterruption = 500 * time.Millisecond
	}
	if tt.InterruptionWords <= 0 {
		tt.InterruptionWords = 2
	}
	if tt.FalseInterruption <= 0 {
		tt.FalseInterruption = 2 * time.Second
	}
	if tt.HoldCap <= 0 {
		tt.HoldCap = 10 * time.Second
	}
	if tt.Language == "" {
		tt.Language = "en"
	}
	if tt.SmartTurnLanguages == nil {
		tt.SmartTurnLanguages = DefaultSmartTurnLanguages
	}
	return tt
}

// frames returns how many whole 20 ms frames d spans, at least one.
func frames(d time.Duration) int {
	return max(1, int((d+audio.FrameDuration-1)/audio.FrameDuration))
}

// smartTurnLanguage reports whether lang's primary subtag is allow-listed.
func (tt TurnTaking) smartTurnLanguage(lang string) bool {
	p := primarySubtag(lang)
	for _, l := range tt.SmartTurnLanguages {
		if primarySubtag(l) == p {
			return true
		}
	}
	return false
}

func primarySubtag(tag string) string {
	if i := strings.IndexAny(tag, "-_"); i >= 0 {
		tag = tag[:i]
	}
	return strings.ToLower(tag)
}
