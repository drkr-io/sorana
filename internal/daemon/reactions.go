package daemon

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"drkr.io/sorana/internal/config"
	"drkr.io/sorana/internal/session"
	"drkr.io/sorana/internal/session/reaction"
	"drkr.io/sorana/provider"
)

// reactionLoadTimeout bounds synthesising uncached Reaction assets at
// start.
const reactionLoadTimeout = 30 * time.Second

// loadReactions builds the Reaction and notice assets. Assets that fail
// to load are logged and left out: their Reactions are reported
// unavailable and their notices are skipped.
func loadReactions(cfg *config.Config, synth provider.Synthesizer, log *slog.Logger) session.Reactions {
	rc := cfg.Reactions
	rx := session.Reactions{Greeting: rc.Notices.Greeting, Sorry: rc.Notices.Sorry}
	if len(rc.Kinds) == 0 {
		return rx
	}
	dir := rc.CacheDir
	if dir == "" {
		if d, err := os.UserCacheDir(); err == nil {
			dir = filepath.Join(d, "sorana", "reactions")
		}
	}
	kinds := make([]reaction.Kind, len(rc.Kinds))
	for i, k := range rc.Kinds {
		kinds[i] = reaction.Kind{ID: k.ID, Variants: make([]reaction.Variant, len(k.Variants))}
		for j, v := range k.Variants {
			kinds[i].Variants[j] = reaction.Variant{
				Language: v.Language, Voice: v.Voice, Band: band(v.Band), File: v.File, Text: v.Text,
			}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), reactionLoadTimeout)
	defer cancel()
	lib, err := reaction.Load(ctx, kinds, reaction.Options{
		TTS: synth, Provider: cfg.Providers.TTS.Kind, Voice: cfg.Providers.TTS.Voice, CacheDir: dir,
	})
	if err != nil {
		log.Warn("some reaction assets are unavailable", "err", err)
	}
	rx.Library = lib
	return rx
}

func band(s string) reaction.Band {
	switch s {
	case "low":
		return reaction.Low
	case "high":
		return reaction.High
	}
	return reaction.Mid
}
