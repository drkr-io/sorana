package session

import (
	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/prosody"
)

// Acoustic-analysis events, one per committed Turn and analysis, in commit
// order.
type (
	// observed is the listener's prosody Observation of a committed Turn.
	observed struct{ obs *prosody.Observation }
	// emotionResult is the emotion classifier's result for a committed
	// Turn: emotion scores only, or nil for none.
	emotionResult struct {
		m   *soranav1.AcousticObservation
		err error
	}
)

// observation is a committed revision's acoustic.observation, waiting for
// its prosody features and emotion scores.
type observation struct {
	turn             string
	revision         uint64
	prosody, emotion bool // still awaited
	// dropped: the Turn reopened; the next commit covers the whole Turn.
	dropped bool
	m       *soranav1.AcousticObservation
}

// observe queues the acoustic.observation of t's committed revision.
func (c *controller) observe(t *turn) {
	if !c.prosody && !c.emotion {
		return
	}
	c.observing = append(c.observing, &observation{
		turn: t.id, revision: t.revision, prosody: c.prosody, emotion: c.emotion,
		m: &soranav1.AcousticObservation{TurnId: t.id, Revision: t.revision},
	})
}

// unobserve drops t's last committed revision's observation if it has not
// been sent.
func (c *controller) unobserve(t *turn) {
	for _, o := range c.observing {
		if o.turn == t.id && o.revision == t.revision {
			o.dropped = true
		}
	}
}

func (c *controller) onObserved(p *prosody.Observation) {
	for _, o := range c.observing {
		if !o.prosody {
			continue
		}
		o.prosody = false
		m := p.Proto(o.turn, o.revision)
		m.Emotions, m.EmotionModel = o.m.Emotions, o.m.EmotionModel
		o.m = m
		break
	}
	c.flushObservations()
}

func (c *controller) onEmotion(e emotionResult) {
	for _, o := range c.observing {
		if !o.emotion {
			continue
		}
		o.emotion = false
		switch {
		case e.err != nil:
			c.tracef("turn %s emotion classification failed", o.turn)
		case e.m != nil:
			o.m.Emotions, o.m.EmotionModel = e.m.GetEmotions(), e.m.GetEmotionModel()
		}
		break
	}
	c.flushObservations()
}

// flushObservations sends complete observations in commit order.
func (c *controller) flushObservations() {
	for len(c.observing) > 0 {
		o := c.observing[0]
		if o.prosody || o.emotion {
			return
		}
		c.observing[0] = nil
		c.observing = c.observing[1:]
		switch {
		case o.dropped:
			c.tracef("turn %s acoustic observation of revision %d dropped: reopened", o.turn, o.revision)
		case !c.prosody && len(o.m.Emotions) == 0:
		default:
			c.tracef("turn %s acoustic observation: %d features, %d emotions", o.turn, len(o.m.Features), len(o.m.Emotions))
			c.emit(&soranav1.EngineMessage{Payload: &soranav1.EngineMessage_AcousticObservation{AcousticObservation: o.m}})
		}
	}
}
