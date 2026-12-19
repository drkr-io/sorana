package config

import (
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"time"
)

// Telemetry configures metrics, traces and log pseudonymisation.
type Telemetry struct {
	// OTLP pushes metrics and traces to a collector over OTLP/HTTP. Off
	// when unset; nothing is exported.
	OTLP *OTLP `yaml:"otlp,omitempty"`
	// SaltFile holds the per-install key that hashes participant and
	// Matrix identifiers in logs. Created on first start; defaults to
	// sorana/log-salt in the user's config directory.
	SaltFile string `yaml:"salt_file"`
	// RawIdentifiers logs participant and Matrix identifiers unhashed. A
	// debug flag, logged loudly at startup.
	RawIdentifiers bool `yaml:"raw_identifiers,omitempty"`
	// LogLevel is debug, info, warn or error; info when unset. debug is a
	// debug flag, logged loudly at startup. No level logs conversation
	// text.
	LogLevel string `yaml:"log_level,omitempty"`
}

// logLevels maps LogLevel values to slog levels.
var logLevels = map[string]slog.Level{
	"debug": slog.LevelDebug,
	"info":  slog.LevelInfo,
	"warn":  slog.LevelWarn,
	"error": slog.LevelError,
}

// Level returns the configured log level.
func (t Telemetry) Level() slog.Level { return logLevels[t.LogLevel] }

// OTLP is an OTLP/HTTP collector.
type OTLP struct {
	// Endpoint is the collector's base URL, such as
	// "https://collector:4318"; signals go to /v1/traces and /v1/metrics.
	// Collector headers come from OTEL_EXPORTER_OTLP_HEADERS.
	Endpoint string `yaml:"endpoint"`
	// Interval is the metric push interval; 60 s when unset.
	Interval time.Duration `yaml:"interval,omitempty"`
}

func (c *Config) applyTelemetryDefaults() {
	if c.Telemetry.SaltFile == "" {
		if d, err := os.UserConfigDir(); err == nil {
			c.Telemetry.SaltFile = filepath.Join(d, "sorana", "log-salt")
		}
	}
}

func (c *Config) validateTelemetry(p *problems) {
	t := c.Telemetry
	switch {
	case t.SaltFile == "":
		p.add("telemetry.salt_file", "not set, and no user config directory to default to")
	case !filepath.IsAbs(t.SaltFile):
		p.add("telemetry.salt_file", fmt.Sprintf("%q is not an absolute path", t.SaltFile))
	}
	if _, ok := logLevels[t.LogLevel]; !ok && t.LogLevel != "" {
		p.add("telemetry.log_level", fmt.Sprintf("unknown level %q; one of debug, info, warn, error", t.LogLevel))
	}
	if t.OTLP == nil {
		return
	}
	if u, err := url.Parse(t.OTLP.Endpoint); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		p.add("telemetry.otlp.endpoint", fmt.Sprintf("%q is not an http(s) URL", t.OTLP.Endpoint))
	}
	if t.OTLP.Interval < 0 {
		p.add("telemetry.otlp.interval", "must not be negative")
	}
}
