package daemon

import (
	"log/slog"

	"drkr.io/sorana/internal/config"
	"drkr.io/sorana/internal/timeline"
)

// newTimelines opens the timeline store when timelines are on, and says so
// loudly: they record every Session's controller inputs and outputs.
func newTimelines(cfg *config.Config, log *slog.Logger) (*timeline.Store, error) {
	if cfg.Timeline == nil {
		return nil, nil
	}
	s, err := timeline.NewStore(timeline.Options{
		Dir: cfg.Timeline.Dir,
		OnError: func(err error) {
			log.Warn("timeline recording failed", "err", err)
		},
	})
	if err != nil {
		return nil, err
	}
	log.Warn("session timelines are ON: every Session's controller inputs and outputs are written to disk, text replaced by length and word count (timeline.dir)",
		"dir", s.Dir(), "max_bytes", timeline.DefaultMaxBytes, "keep", timeline.DefaultKeep, "data_class", "metadata")
	return s, nil
}
