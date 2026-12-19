package daemon

import (
	"context"
	"log/slog"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/config"
	"drkr.io/sorana/internal/models"
	"drkr.io/sorana/internal/provider/emotion"
)

// newEmotion loads the emotion2vec+ adapter when its model is enabled, so
// each Session announces emotion_inference. Without licence acceptance
// Load fails and so does daemon start. The adapter lives as long as the
// process.
func newEmotion(cfg *config.Config, res *models.Resolved, log *slog.Logger) (func(context.Context, []int16) (*soranav1.AcousticObservation, error), error) {
	if res == nil || res.Models[emotion.ModelID] == "" {
		return nil, nil
	}
	a, err := emotion.Load(emotion.Options{Resolved: res, AcceptedLicenses: cfg.Models.AcceptLicenses})
	if err != nil {
		return nil, err
	}
	log.Info("emotion inference enabled", "model", emotion.ModelID, "capability", emotion.Capability)
	return a.Observe, nil
}
