// Package prosody measures pure-Go prosody features of a Participant's
// speech: pitch (F0), energy, a speaking-rate proxy and pauses. It reports
// each committed Turn's features as raw values and as z-scores against a
// per-Session baseline. It outputs features, never emotion labels.
//
// The baseline is a bounded running mean and variance per feature. It lives
// only in the Analyzer, so it lasts for the Session and is never persisted.
//
// # Session hook
//
// One Analyzer serves one Session's listener goroutine; it is not safe for
// concurrent use. Its calls mirror the listener's segment bookkeeping:
//
//   - Frame(f, speech) for every inbound 16 kHz frame, after VAD, with the
//     VAD decision. Gated frames are included; the hook resolves them below.
//   - EndSegment() at each VAD stop the listener numbers as a segment (not
//     gated), so Analyzer and listener count segments alike.
//   - DropSegment() where the listener discards gated speech as a user
//     backchannel.
//   - Commit(segment) where the listener handles cmdTurnEnded with that last
//     segment. It returns the Turn's Observation for acoustic.observation.
//     Speech after that segment stays for the next Turn.
//   - Reopen() when the committed Turn reopens. Its features and the
//     baseline revert, and the next Commit covers the whole Turn.
//
// Every call is allocation-free.
package prosody

import (
	"math"
	"time"

	"drkr.io/sorana/audio"
)

// Feature indexes a Turn-level prosody feature. The order matches the
// proto ProsodyFeatureKind enum, offset by its unspecified zero value.
type Feature int

const (
	// PitchMean is the mean F0 of voiced frames, in semitones relative to
	// 100 Hz.
	PitchMean Feature = iota
	// PitchSD is the standard deviation of F0 over voiced frames, in
	// semitones.
	PitchSD
	// EnergyMean is the mean frame energy of speech frames, in dBFS.
	EnergyMean
	// EnergySD is the standard deviation of frame energy over speech
	// frames, in dB.
	EnergySD
	// Rate is the speaking-rate proxy: voiced energy peaks (syllable
	// nuclei) per second of speech time.
	Rate
	// PauseRatio is pause time over speech plus pause time, 0 to 1.
	PauseRatio
	// PauseMean is the mean pause length, in milliseconds.
	PauseMean
	// NumFeatures is the number of features.
	NumFeatures
)

var featureNames = [NumFeatures]string{
	"pitch_mean", "pitch_sd", "energy_mean", "energy_sd", "rate", "pause_ratio", "pause_mean",
}

func (f Feature) String() string {
	if f < 0 || f >= NumFeatures {
		return "unknown"
	}
	return featureNames[f]
}

// sdFloor bounds each feature's baseline standard deviation from below, so
// a near-constant baseline cannot blow z-scores up. Each floor is roughly
// the smallest difference worth reporting in the feature's unit.
var sdFloor = [NumFeatures]float64{
	PitchMean:  0.5,
	PitchSD:    0.25,
	EnergyMean: 1,
	EnergySD:   0.5,
	Rate:       0.25,
	PauseRatio: 0.02,
	PauseMean:  20,
}

const (
	// minVoicedFrames is the voiced time a Turn needs for pitch features.
	minVoicedFrames = 5
	// minRateFrames is the speech time a Turn needs for Rate.
	minRateFrames = 25
	// maxClosed bounds the closed segments awaiting a Commit. Commits
	// follow VAD stops within seconds, so a handful suffices; overflow
	// folds into the newest entry.
	maxClosed = 16
	frameMs   = int(audio.FrameDuration / time.Millisecond)
)

// Config tunes an Analyzer. Zero fields take defaults.
type Config struct {
	// MinPitchHz and MaxPitchHz bound the F0 search. Defaults 60 and
	// 500 Hz; MinPitchHz is at least 50 Hz.
	MinPitchHz, MaxPitchHz float64
	// MinPause is the shortest silence within a Turn that counts as a
	// pause; shorter gaps count as speech time. Default 100 ms.
	MinPause time.Duration
	// Window bounds the baseline: after Window Turns it becomes an
	// exponentially weighted mean and variance with weight 1/Window.
	// Default 50.
	Window int
	// MinTurns is the number of Turns with a feature defined before that
	// feature is z-scored. Default 3.
	MinTurns int
}

func (c Config) withDefaults() Config {
	if c.MinPitchHz == 0 {
		c.MinPitchHz = 60
	}
	c.MinPitchHz = max(c.MinPitchHz, minPitchFloor)
	if c.MaxPitchHz == 0 {
		c.MaxPitchHz = 500
	}
	if c.MinPause == 0 {
		c.MinPause = 100 * time.Millisecond
	}
	if c.Window == 0 {
		c.Window = 50
	}
	if c.MinTurns == 0 {
		c.MinTurns = 3
	}
	return c
}

// Observation is one committed Turn's prosody.
type Observation struct {
	// Raw holds each feature in its own unit; Valid tells which are
	// defined for this Turn (pitch needs voiced speech, PauseMean a pause).
	Raw   [NumFeatures]float64
	Valid [NumFeatures]bool
	// Z holds the z-score of each Raw value against the Session baseline
	// before this Turn; HasZ tells which are set.
	Z    [NumFeatures]float64
	HasZ [NumFeatures]bool
	// BaselineTurns is the number of Turns in the baseline before this
	// one.
	BaselineTurns int
	// SpeechMs, VoicedMs and PauseCount describe the Turn's extent.
	SpeechMs, VoicedMs, PauseCount int
}

// Analyzer extracts prosody features for one Session.
type Analyzer struct {
	cfg      Config
	minPause int64 // frames

	pitch pitchTracker
	peaks peakCounter

	frame int64 // index of the next frame

	open    span
	closed  [maxClosed]closedSpan
	nClosed int
	segment int // number of the open segment

	carry    span // reopened Turn, prepended to the next Commit
	last     span // last committed Turn, for Reopen
	reopened bool // last is no longer reopenable

	base     baseline
	lastBase baseline // baseline before the last Commit
}

type closedSpan struct {
	segment int
	s       span
}

// New returns an Analyzer with an empty baseline.
func New(cfg Config) *Analyzer {
	cfg = cfg.withDefaults()
	a := &Analyzer{
		cfg:      cfg,
		minPause: int64(max(1, int(cfg.MinPause/audio.FrameDuration))),
		reopened: true,
	}
	a.pitch.init(audio.InRate, cfg.MinPitchHz, cfg.MaxPitchHz)
	a.peaks.reset()
	a.open.reset()
	a.carry.reset()
	a.base.window = cfg.Window
	return a
}

// Frame analyses one inbound frame; speech is the VAD decision for it.
// The Analyzer does not retain f.
func (a *Analyzer) Frame(f audio.Frame, speech bool) {
	idx := a.frame
	a.frame++
	db, blocks := frameEnergy(f)
	f0, voiced := 0.0, false
	if speech && db > voicingFloorDB {
		f0, voiced = a.pitch.estimate(f)
	} else {
		a.pitch.push(f)
	}
	nuclei := 0
	for _, b := range blocks {
		if a.peaks.add(b, speech && voiced) {
			nuclei++
		}
	}
	a.open.nuclei += nuclei
	if !speech {
		return
	}
	a.open.speech(idx, a.minPause)
	a.open.energy.add(db)
	if voiced {
		a.open.pitch.add(semitones(f0))
	}
}

// EndSegment closes the open segment at a VAD stop.
func (a *Analyzer) EndSegment() {
	c := closedSpan{segment: a.segment, s: a.open}
	a.segment++
	a.open.reset()
	if a.nClosed == maxClosed {
		last := &a.closed[maxClosed-1]
		last.s.append(&c.s, a.minPause)
		last.segment = c.segment
		return
	}
	a.closed[a.nClosed] = c
	a.nClosed++
}

// DropSegment discards the open segment: its speech was a user
// backchannel.
func (a *Analyzer) DropSegment() {
	a.open.reset()
}

// Commit ends the Turn whose last segment is segment and returns its
// Observation. It z-scores the Turn against the baseline, then adds it to
// the baseline.
func (a *Analyzer) Commit(segment int) Observation {
	t := a.carry
	a.carry.reset()
	n := 0
	for ; n < a.nClosed && a.closed[n].segment <= segment; n++ {
		t.append(&a.closed[n].s, a.minPause)
	}
	a.nClosed = copy(a.closed[:], a.closed[n:a.nClosed])

	var o Observation
	t.features(&o)
	a.lastBase = a.base
	a.base.score(&o, a.cfg.MinTurns)
	a.base.update(&o)
	a.last = t
	a.reopened = false
	return o
}

// Reopen withdraws the last Commit: the baseline reverts and the Turn's
// features carry into the next Commit. It applies at most once per Commit.
func (a *Analyzer) Reopen() {
	if a.reopened {
		return
	}
	a.reopened = true
	a.base = a.lastBase
	a.carry = a.last
}

// semitones converts hz to semitones relative to 100 Hz.
func semitones(hz float64) float64 { return 12 * math.Log2(hz/100) }
