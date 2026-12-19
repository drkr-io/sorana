package prosody

import soranav1 "drkr.io/sorana/api/sorana/v1"

// Proto returns o as the acoustic.observation payload for the Turn's
// committed revision. Undefined features are omitted; z is set only where
// HasZ is.
func (o *Observation) Proto(turnID string, revision uint64) *soranav1.AcousticObservation {
	m := &soranav1.AcousticObservation{
		TurnId:        turnID,
		Revision:      revision,
		BaselineTurns: uint32(o.BaselineTurns),
		SpeechMs:      uint32(o.SpeechMs),
		VoicedMs:      uint32(o.VoicedMs),
		PauseCount:    uint32(o.PauseCount),
	}
	for f := range NumFeatures {
		if !o.Valid[f] {
			continue
		}
		p := &soranav1.ProsodyFeature{
			Kind:  soranav1.ProsodyFeatureKind(f + 1),
			Value: o.Raw[f],
		}
		if o.HasZ[f] {
			z := o.Z[f]
			p.Z = &z
		}
		m.Features = append(m.Features, p)
	}
	return m
}
