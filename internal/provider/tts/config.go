package tts

import (
	"fmt"

	"drkr.io/sorana/internal/clock"
	"drkr.io/sorana/internal/config"
	"drkr.io/sorana/provider"
)

// FromConfig builds the adapter a validated TTS config names, resolving
// its API key. It handles config.TTSOpenAI and config.TTSCartesia.
func FromConfig(c config.TTS, clk clock.Clock) (provider.Synthesizer, error) {
	var key string
	if c.APIKey != nil {
		s, err := c.APIKey.Resolve()
		if err != nil {
			return nil, fmt.Errorf("providers.tts.api_key: %w", err)
		}
		key = s.Reveal()
	}
	m := mappingFromConfig(c.Expressions)
	switch c.Kind {
	case config.TTSOpenAI:
		a, err := NewOpenAI(OpenAIOptions{
			BaseURL: c.BaseURL, Model: c.Model, Voice: c.Voice,
			SampleRate: c.SampleRate, APIKey: key, Expressions: m,
		})
		if err != nil {
			return nil, err
		}
		return a, nil
	case config.TTSCartesia:
		a, err := NewCartesia(CartesiaOptions{
			URL: c.BaseURL, Model: c.Model, Voice: c.Voice,
			SampleRate: c.SampleRate, APIKey: key, Expressions: m, Clock: clk,
		})
		if err != nil {
			return nil, err
		}
		return a, nil
	}
	return nil, fmt.Errorf("tts: unknown kind %q", c.Kind)
}
