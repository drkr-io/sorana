package daemon

import (
	"fmt"

	"drkr.io/sorana/internal/clock"
	"drkr.io/sorana/internal/config"
	"drkr.io/sorana/internal/provider/policy"
	"drkr.io/sorana/internal/provider/stt"
	"drkr.io/sorana/internal/provider/transcribe"
	"drkr.io/sorana/internal/testsupport/fake"
)

// newProviders builds the configured ASR and TTS failover lists under the
// reliability policy, sharing one Monitor whose health events go to
// health. fakeASR scripts the fake ASR's transcripts. meter records
// usage and enforces budgets.
func newProviders(cfg *config.Config, clk clock.Clock, fakeASR []string, health func(policy.Health), meter policy.Meter) (*policy.ASR, *policy.TTS, error) {
	ps := cfg.Providers
	mon := policy.NewMonitor(clk, ps.Cooldown, health)

	asrs := make([]policy.ASREntry, 0, 1+len(ps.ASR.Failover))
	for i, c := range append([]config.ASR{ps.ASR}, ps.ASR.Failover...) {
		e, err := newASR(c, clk, fakeASR)
		if err != nil {
			return nil, nil, fmt.Errorf("providers.asr%s: %w", failoverPath(i), err)
		}
		e.Entry = policy.Entry{Name: c.ProviderName(), Paid: c.Paid}
		asrs = append(asrs, e)
	}
	asr, err := policy.NewASR(policy.ASROptions{
		Entries: asrs, Monitor: mon, Clock: clk, Meter: meter,
		Batch:  transcribe.BatchOptions{MaxSegment: ps.ASR.MaxSegment},
		Stream: policy.StreamOptions{IdleTimeout: ps.ASR.IdleTimeout},
	})
	if err != nil {
		return nil, nil, err
	}

	ttss := make([]policy.TTSEntry, 0, 1+len(ps.TTS.Failover))
	for i, c := range append([]config.TTS{ps.TTS}, ps.TTS.Failover...) {
		s, err := newTTS(c, clk)
		if err != nil {
			return nil, nil, fmt.Errorf("providers.tts%s: %w", failoverPath(i), err)
		}
		ttss = append(ttss, policy.TTSEntry{Entry: policy.Entry{Name: c.ProviderName(), Paid: c.Paid}, Synth: s})
	}
	tts, err := policy.NewTTS(policy.TTSOptions{Entries: ttss, Monitor: mon, Clock: clk, Meter: meter})
	if err != nil {
		return nil, nil, err
	}
	return asr, tts, nil
}

// failoverPath is the config path suffix of entry i: the primary, or a
// failover alternative.
func failoverPath(i int) string {
	if i == 0 {
		return ""
	}
	return fmt.Sprintf(".failover[%d]", i-1)
}

// newASR builds the batch or streaming provider an ASR config names,
// resolving its API key.
func newASR(c config.ASR, clk clock.Clock, fakeASR []string) (policy.ASREntry, error) {
	var key string
	if c.APIKey != nil {
		s, err := c.APIKey.Resolve()
		if err != nil {
			return policy.ASREntry{}, fmt.Errorf("api_key: %w", err)
		}
		key = s.Reveal()
	}
	switch c.Kind {
	case "fake":
		return policy.ASREntry{Batch: &fake.BatchASR{Texts: fakeASR, Sleep: sleeper(clk)}}, nil
	case config.ASROpenAI:
		b, err := stt.NewOpenAI(stt.OpenAIOptions{BaseURL: c.BaseURL, Model: c.Model, Language: c.Language, APIKey: key})
		return policy.ASREntry{Batch: b}, err
	case config.ASRRealtime:
		s, err := stt.NewRealtime(stt.RealtimeOptions{
			URL: c.BaseURL, Model: c.Model, Language: c.Language, APIKey: key,
			Partials: c.Partials == nil || *c.Partials,
		})
		return policy.ASREntry{Stream: s}, err
	}
	return policy.ASREntry{}, fmt.Errorf("unknown kind %q", c.Kind)
}
