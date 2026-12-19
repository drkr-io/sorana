package daemon

import (
	"log/slog"

	"drkr.io/sorana/internal/config"
	"drkr.io/sorana/internal/redact"
)

// Data classes a destination receives, from most to least sensitive.
const (
	// classAudio is the caller's voice.
	classAudio = "audio"
	// classText is conversation text: transcripts or Response text.
	classText = "text"
	// classMetadata is IDs, timings, counters and call signalling, never
	// audio or conversation text.
	classMetadata = "metadata"
)

// inProcess is the location of a destination that never leaves the
// daemon's process.
const inProcess = "in-process"

// logStartup logs each debug flag that is on as a WARN line, then one
// INFO line per configured destination naming the data class it
// receives, so operators see their privacy boundaries
// (docs/trust-boundaries.md). Remote locations are logged without user
// info or query, which may carry credentials.
func logStartup(log *slog.Logger, cfg *config.Config, emotion bool) {
	t := cfg.Telemetry
	if t.LogLevel == "debug" {
		log.Warn("DEBUG FLAG ON: debug logging (telemetry.log_level: debug); lines carry IDs and timings, never conversation text or secrets",
			"flag", "telemetry.log_level")
	}
	if t.RawIdentifiers {
		log.Warn("DEBUG FLAG ON: participant and Matrix identifiers are logged unhashed (telemetry.raw_identifiers)",
			"flag", "telemetry.raw_identifiers")
	}

	flow := func(dest, kind, location, class string) {
		log.Info("data flow", "destination", dest, "kind", kind, "location", location, "data_class", class)
	}
	agent := "unix socket " + cfg.Socket.Path
	if cfg.Remote != nil {
		agent += " and mTLS " + cfg.Remote.Address
	}
	flow("agent", cfg.Agent, agent, classText)
	if cfg.Speculation.Enabled {
		flow("agent drafts", cfg.Agent, agent, classText)
	}
	p := cfg.Providers
	flow("asr", p.ASR.Kind, providerLocation(p.ASR.Kind, p.ASR.BaseURL), classAudio)
	for _, f := range p.ASR.Failover {
		flow("asr failover", f.Kind, providerLocation(f.Kind, f.BaseURL), classAudio)
	}
	flow("tts", p.TTS.Kind, providerLocation(p.TTS.Kind, p.TTS.BaseURL), classText)
	for _, f := range p.TTS.Failover {
		flow("tts failover", f.Kind, providerLocation(f.Kind, f.BaseURL), classText)
	}
	flow("vad", p.VAD.Kind, inProcess, classAudio)
	if p.Turn.Kind != config.TurnNone {
		flow("turn", p.Turn.Kind, inProcess, classAudio)
	}
	if emotion {
		flow("emotion", "emotion2vec+", inProcess, classAudio)
	}
	flow("call media", "livekit", "the SFUs each Join descriptor names", classAudio)
	if cfg.Matrix != nil {
		flow("matrix", "homeserver", redact.URL(cfg.Matrix.Homeserver), classMetadata)
	}
	if o := t.OTLP; o != nil {
		flow("telemetry", "otlp", redact.URL(o.Endpoint), classMetadata)
	}
}

// providerLocation is where a provider runs: in process for the fakes,
// else its endpoint.
func providerLocation(kind, baseURL string) string {
	if kind == "fake" {
		return inProcess
	}
	return redact.URL(baseURL)
}
