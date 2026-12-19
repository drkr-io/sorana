package config

import (
	"fmt"
	"slices"
	"time"
)

// ASROpenAI is an OpenAI-compatible /audio/transcriptions endpoint.
const ASROpenAI = "openai"

// ASRRealtime is an OpenAI Realtime-protocol transcription WebSocket.
const ASRRealtime = "openai_realtime"

// DefaultCooldown is how long an exhausted provider is skipped.
const DefaultCooldown = time.Minute

// MaxSegment bounds providers.asr.max_segment.
const (
	MinSegment = time.Second
	MaxSegment = 5 * time.Minute
)

// ProviderName is the name the provider is known by: Name, or Kind when
// unset.
func (a ASR) ProviderName() string {
	if a.Name != "" {
		return a.Name
	}
	return a.Kind
}

// ProviderName is the name the provider is known by: Name, or Kind when
// unset.
func (t TTS) ProviderName() string {
	if t.Name != "" {
		return t.Name
	}
	return t.Kind
}

func (ps Providers) validate(p *problems) {
	if ps.Cooldown < 0 {
		p.add("providers.cooldown", "must not be negative")
	}
	if m := ps.ASR.MaxSegment; m != 0 && (m < MinSegment || m > MaxSegment) {
		p.add("providers.asr.max_segment", fmt.Sprintf("%s; use %s to %s", m, MinSegment, MaxSegment))
	}
	names := []string{ps.ASR.ProviderName()}
	ps.ASR.validate(p, "providers.asr")
	for i, f := range ps.ASR.Failover {
		at := fmt.Sprintf("providers.asr.failover[%d]", i)
		f.validate(p, at)
		validateFailover(p, at, f.Paid, len(f.Failover) > 0)
		if f.MaxSegment != 0 {
			p.add(at+".max_segment", "set it on the primary only")
		}
		if f.IdleTimeout != 0 {
			p.add(at+".idle_timeout", "set it on the primary only")
		}
		names = validateName(p, at, f.ProviderName(), names)
	}
	names = []string{ps.TTS.ProviderName()}
	ps.TTS.validateEntry(p, "providers.tts")
	for i, f := range ps.TTS.Failover {
		at := fmt.Sprintf("providers.tts.failover[%d]", i)
		f.validateEntry(p, at)
		validateFailover(p, at, f.Paid, len(f.Failover) > 0)
		names = validateName(p, at, f.ProviderName(), names)
	}
}

func (a ASR) validate(p *problems, at string) {
	validateKind(p, at+".kind", a.Kind, ASRKinds)
	if len(a.Script) > 0 && a.Kind != "fake" {
		p.add(at+".script", "only a fake provider takes a script")
	}
	if a.Kind == ASROpenAI {
		validateBaseURL(p, at+".base_url", a.BaseURL, "http", "https")
		if a.Model == "" {
			p.add(at+".model", "required")
		}
	}
	if a.Kind == ASRRealtime {
		validateBaseURL(p, at+".base_url", a.BaseURL, "ws", "wss")
	}
	if a.Partials != nil && a.Kind != ASRRealtime {
		p.add(at+".partials", "only an openai_realtime provider takes it")
	}
	if a.IdleTimeout < 0 {
		p.add(at+".idle_timeout", "must not be negative")
	}
}

func (t TTS) validateEntry(p *problems, at string) {
	validateKind(p, at+".kind", t.Kind, TTSKinds)
	if !slices.Contains(TTSRates, t.SampleRate) {
		p.add(at+".sample_rate", fmt.Sprintf("%d Hz is not supported; use 16000, 24000 or 48000", t.SampleRate))
	}
	t.validate(p, at)
}

// validateFailover applies the failover rules to one alternative: it is
// never paid, and lists no alternatives of its own.
func validateFailover(p *problems, at string, paid, nested bool) {
	if paid {
		p.add(at+".paid", "a paid provider is never a failover target")
	}
	if nested {
		p.add(at+".failover", "set failover on the primary only")
	}
}

// validateName reports a provider name already in names and returns
// names with it.
func validateName(p *problems, at, name string, names []string) []string {
	if slices.Contains(names, name) {
		p.add(at+".name", fmt.Sprintf("duplicate provider name %q; set a unique name", name))
	}
	return append(names, name)
}

// failoverSecrets lists the failover entries' set API keys.
func (ps Providers) failoverSecrets() []secretField {
	var s []secretField
	for i, f := range ps.ASR.Failover {
		if f.APIKey != nil {
			s = append(s, secretField{fmt.Sprintf("providers.asr.failover[%d].api_key", i), f.APIKey})
		}
	}
	for i, f := range ps.TTS.Failover {
		if f.APIKey != nil {
			s = append(s, secretField{fmt.Sprintf("providers.tts.failover[%d].api_key", i), f.APIKey})
		}
	}
	return s
}
