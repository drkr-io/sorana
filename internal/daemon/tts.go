package daemon

import (
	"time"

	"drkr.io/sorana/internal/clock"
	"drkr.io/sorana/internal/config"
	"drkr.io/sorana/internal/provider/tts"
	"drkr.io/sorana/internal/testsupport/fake"
	"drkr.io/sorana/provider"
)

// newTTS builds the Synthesizer the config names.
func newTTS(c config.TTS, clk clock.Clock) (provider.Synthesizer, error) {
	if c.Kind == "fake" {
		return &fake.TTS{
			Clock:         clk,
			FramesPerRune: 3,
			ChunkFrames:   25,
			FirstAudio:    150 * time.Millisecond,
			ChunkEvery:    300 * time.Millisecond,
		}, nil
	}
	return tts.FromConfig(c, clk)
}
