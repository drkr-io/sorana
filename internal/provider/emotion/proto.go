package emotion

import (
	"context"
	"errors"

	soranav1 "drkr.io/sorana/api/sorana/v1"
)

// Observe classifies a committed Turn's speech for the Session and
// returns its emotion fields, without turn ID and revision, which the
// Session sets. Speech shorter than MinSpeech yields no observation.
func (a *Adapter) Observe(ctx context.Context, speech []int16) (*soranav1.AcousticObservation, error) {
	o, err := a.Classify(ctx, speech)
	if errors.Is(err, ErrTooShort) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return o.Proto("", 0), nil
}

// Proto returns o as the acoustic.observation payload for the Turn's
// committed revision. It sets only the emotion fields; the listener merges
// them with the Turn's prosody features.
func (o *Observation) Proto(turnID string, revision uint64) *soranav1.AcousticObservation {
	m := &soranav1.AcousticObservation{
		TurnId:       turnID,
		Revision:     revision,
		EmotionModel: ModelID,
		Emotions:     make([]*soranav1.EmotionScore, NumLabels),
	}
	for i, s := range o.Scores {
		m.Emotions[i] = &soranav1.EmotionScore{Label: Labels[i], Score: float64(s)}
	}
	return m
}
