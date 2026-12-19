package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"

	"drkr.io/sorana/internal/config"
	"drkr.io/sorana/internal/models"
)

// modelsCmd runs "sorana models fetch": it downloads and verifies the
// enabled models and the runtime they need, ignoring offline mode, so a
// later offline start finds them cached.
func modelsCmd(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] != "fetch" {
		_, _ = fmt.Fprint(stderr, "Usage: sorana models fetch [-config PATH]\n")
		return errUsage
	}
	fs, path := flags("models fetch", stderr)
	if err := parse(fs, args[1:]); err != nil {
		return err
	}
	// Fetching needs no provider secrets.
	c, err := config.Load(*path)
	if err != nil {
		return err
	}
	r, err := ensureModels(ctx, c, slog.New(slog.NewTextHandler(stderr, nil)), false)
	if err != nil {
		return err
	}
	if len(r.Models) == 0 {
		_, err = fmt.Fprintln(stdout, "no models enabled (models.enabled)")
		return err
	}
	for _, id := range slices.Sorted(maps.Keys(r.Models)) {
		if _, err := fmt.Fprintf(stdout, "%s\t%s\n", id, r.Models[id]); err != nil {
			return err
		}
	}
	if r.ONNXRuntime != "" {
		_, err = fmt.Fprintf(stdout, "onnxruntime\t%s\n", r.ONNXRuntime)
	}
	return err
}

// ensureModels makes the config's enabled models available. The daemon
// calls it once at start, before it accepts any call.
func ensureModels(ctx context.Context, c *config.Config, log *slog.Logger, offline bool) (*models.Resolved, error) {
	m := c.Models
	return models.Ensure(ctx, models.Embedded(), models.Options{
		CacheDir:         m.CacheDir,
		Enabled:          m.Enabled,
		Offline:          offline,
		AcceptedLicenses: m.AcceptLicenses,
		ORTLibrary:       m.ONNXRuntime.Library,
		Log:              log,
	})
}
