package main

import (
	"context"
	"io"
	"log/slog"
	"time"

	"drkr.io/sorana/internal/config"
	"drkr.io/sorana/internal/telemetry"
)

// telemetryShutdown bounds the final flush of spans and metrics.
const telemetryShutdown = 5 * time.Second

// setupTelemetry builds the JSON logger at the configured level, with
// identifiers hashed under the per-install salt unless the config asks
// for them raw, and the OTLP exporters when configured. daemon.New logs
// the debug flags and data flows.
func setupTelemetry(ctx context.Context, c *config.Config, stderr io.Writer) (*slog.Logger, *telemetry.Telemetry, error) {
	var key []byte
	if !c.Telemetry.RawIdentifiers {
		var err error
		if key, err = telemetry.LoadSalt(c.Telemetry.SaltFile); err != nil {
			return nil, nil, err
		}
	}
	log := slog.New(telemetry.NewLogHandler(slog.NewJSONHandler(stderr, &slog.HandlerOptions{Level: c.Telemetry.Level()}), key))
	var otlp *telemetry.OTLP
	if o := c.Telemetry.OTLP; o != nil {
		otlp = &telemetry.OTLP{Endpoint: o.Endpoint, Interval: o.Interval}
	}
	tel, err := telemetry.Setup(ctx, otlp, telemetry.Options{
		Log:     log,
		ASR:     c.Providers.ASR.Kind,
		TTS:     c.Providers.TTS.Kind,
		Version: version,
	})
	if err != nil {
		return nil, nil, err
	}
	return log, tel, nil
}

// shutdownTelemetry flushes and stops the exporters.
func shutdownTelemetry(log *slog.Logger, tel *telemetry.Telemetry) {
	ctx, cancel := context.WithTimeout(context.Background(), telemetryShutdown)
	defer cancel()
	if err := tel.Shutdown(ctx); err != nil {
		log.Warn("telemetry shutdown", "err", err)
	}
}
