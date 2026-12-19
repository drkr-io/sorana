package session

import (
	"time"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/clock"
	"drkr.io/sorana/internal/inbox"
	"drkr.io/sorana/internal/session/reaction"
)

const (
	noticeGreeting = reaction.NoticeGreeting
	noticeSorry    = reaction.NoticeSorry
)

// Reactions holds the Reaction and local-notice settings. Zero durations
// take the defaults.
type Reactions struct {
	// Library holds the Reaction and notice assets; nil has none, so every
	// Reaction is unavailable and notices are skipped.
	Library *reaction.Library
	// Cooldown is the least time between two Reactions, requested or
	// autonomous. Default 8 s.
	Cooldown time.Duration
	// BackchannelPause is how long a pause in an open Turn must last,
	// from the last voiced frame, before an autonomous backchannel.
	// Default 600 ms.
	BackchannelPause time.Duration
	// TurnStartGuard is how long after a Turn starts no autonomous
	// backchannel plays. Default 3 s.
	TurnStartGuard time.Duration
	// Greeting plays the notice.greeting asset, the AI-disclosure
	// greeting, at Session start.
	Greeting bool
	// Sorry plays the notice.sorry asset when a Response fails.
	Sorry bool
}

func (r Reactions) withDefaults() Reactions {
	if r.Cooldown <= 0 {
		r.Cooldown = 8 * time.Second
	}
	if r.BackchannelPause <= 0 {
		r.BackchannelPause = 600 * time.Millisecond
	}
	if r.TurnStartGuard <= 0 {
		r.TurnStartGuard = 3 * time.Second
	}
	return r
}

// Reaction-lane events.
type (
	noticeRequest struct {
		kind string
		done chan struct{} // nil: nobody waits
	}
	reactionExpired struct{ q *cue }
	backchannelDue  struct{ token uint64 }
)

// cue is a sound waiting on, or playing in, the Reaction lane: a
// requested Reaction, an autonomous backchannel or a local notice. It
// never takes the Floor and is never heard text.
type cue struct {
	id        string // reaction_id of a requested Reaction
	kind      string
	intensity float32
	notice    bool
	done      chan struct{}
	timer     clock.Timer // TTL of a requested Reaction
	gen       uint64      // Generation while playing
}

func (c *controller) onReactionRequest(m *soranav1.ReactionRequest) {
	q := &cue{id: m.GetReactionId(), kind: m.GetKind(), intensity: m.GetIntensity()}
	if _, ok := c.rx.Library.Pick(q.kind, c.language, q.intensity); !ok {
		c.tracef("reaction %s unavailable", q.id)
		c.reactionResult(q, soranav1.ReactionOutcome_REACTION_OUTCOME_UNAVAILABLE)
		return
	}
	c.tracef("reaction %s requested: %s", q.id, q.kind)
	if ttl := m.GetTtlMs(); ttl > 0 {
		q.timer = c.clk.AfterFunc(time.Duration(min(ttl, maxTTLms))*time.Millisecond, func() {
			c.in.Post(inbox.Normal, reactionExpired{q})
		})
	}
	c.lane = append(c.lane, q)
	c.playCue()
}

// maxTTLms bounds TTLs converted to a Duration.
const maxTTLms = uint64(1<<63-1) / uint64(time.Millisecond)

func (c *controller) onReactionExpired(q *cue) {
	for i, x := range c.lane {
		if x == q {
			c.lane = append(c.lane[:i], c.lane[i+1:]...)
			c.tracef("reaction %s ttl expired", q.id)
			c.reactionResult(q, soranav1.ReactionOutcome_REACTION_OUTCOME_TTL)
			return
		}
	}
}

func (c *controller) onReactionPolicy(m *soranav1.ReactionPolicy) {
	c.policy = append(c.policy[:0], m.GetBackchannelKinds()...)
	c.policyIntensity = m.GetIntensity()
	c.tracef("reaction policy: %d backchannel kinds", len(c.policy))
}

func (c *controller) onNotice(e noticeRequest) {
	if _, ok := c.rx.Library.Pick(e.kind, c.language, 0); !ok {
		c.tracef("notice %s unavailable", e.kind)
		closeDone(e.done)
		return
	}
	c.tracef("notice %s queued", e.kind)
	c.lane = append(c.lane, &cue{kind: e.kind, notice: true, done: e.done})
	c.playCue()
}

func closeDone(ch chan struct{}) {
	if ch != nil {
		close(ch)
	}
}

func (c *controller) reactionResult(q *cue, o soranav1.ReactionOutcome) {
	if q.id == "" {
		return
	}
	c.emit(&soranav1.EngineMessage{Payload: &soranav1.EngineMessage_ReactionResult{ReactionResult: &soranav1.ReactionResult{
		ReactionId: q.id, Outcome: o,
	}}})
}

// cooling reports whether a Reaction played within the cooldown.
func (c *controller) cooling() bool {
	return c.reacted && c.clk.Now().Sub(c.lastReaction) < c.rx.Cooldown
}

// playCue plays the first cue in the lane when nothing is publishing in
// it, no Response holds the Floor and the Session is not suspended. A
// requested Reaction waits for a user pause or Floor gap; a local notice
// does not. A Reaction within the cooldown is dropped.
func (c *controller) playCue() {
	if c.sounding != nil || c.active != nil || c.suspended || c.ctx.Err() != nil {
		return
	}
	speaking := c.turn != nil && c.turn.speaking
	for len(c.lane) > 0 {
		q := c.lane[0]
		if !q.notice && speaking {
			return
		}
		c.lane = c.lane[1:]
		if q.timer != nil {
			q.timer.Stop()
			q.timer = nil
		}
		if !q.notice && c.cooling() {
			c.tracef("reaction %s dropped: cooldown", q.id)
			c.reactionResult(q, soranav1.ReactionOutcome_REACTION_OUTCOME_COOLDOWN)
			continue
		}
		pcm, ok := c.rx.Library.Pick(q.kind, c.language, q.intensity)
		if !ok {
			c.tracef("%s %s unavailable", cueName(q), q.kind)
			c.reactionResult(q, soranav1.ReactionOutcome_REACTION_OUTCOME_UNAVAILABLE)
			closeDone(q.done)
			continue
		}
		c.play(q, pcm)
		if !q.notice {
			c.reactionResult(q, soranav1.ReactionOutcome_REACTION_OUTCOME_PLAYED)
		}
		return
	}
}

func cueName(q *cue) string {
	switch {
	case q.notice:
		return "notice"
	case q.id == "":
		return "backchannel"
	}
	return "reaction"
}

// play sends q's audio to the speaker under a Generation of its own: it
// is exempt from ducking and from the Response's Generation, but a flush
// of the lane drops it.
func (c *controller) play(q *cue, pcm []int16) {
	c.gen++
	q.gen = c.gen
	c.sounding = q
	c.spk.reactGen.Store(q.gen)
	if !q.notice {
		c.reacted, c.lastReaction = true, c.clk.Now()
	}
	switch {
	case q.notice:
		c.tracef("notice %s playing, generation %d", q.kind, q.gen)
	case q.id == "":
		c.tracef("backchannel %s playing, generation %d", q.kind, q.gen)
	default:
		c.tracef("reaction %s playing %s, generation %d", q.id, q.kind, q.gen)
	}
	c.spk.in.Post(inbox.Normal, speakerEvent{cmd: spkReaction, gen: q.gen, chunk: chunk{gen: q.gen, pcm: pcm, final: true}})
}

// cueFinished ends the playing cue when the speaker published its last
// frame or dropped it.
func (c *controller) cueFinished(e playback) bool {
	q := c.sounding
	if q == nil || e.gen != q.gen {
		return false
	}
	if e.kind == playbackFinished || e.kind == playbackFlushed {
		c.sounding = nil
		closeDone(q.done)
		c.tracef("%s %s finished", cueName(q), q.kind)
		c.startNext()
	}
	return true
}

// stopCue drops the playing cue's audio.
func (c *controller) stopCue() {
	q := c.sounding
	if q == nil {
		return
	}
	c.sounding = nil
	c.spk.reactGen.Store(0)
	c.tracef("%s %s stopped", cueName(q), q.kind)
	closeDone(q.done)
}

// armBackchannel schedules an autonomous backchannel check for the pause
// that began at the last voiced frame, the VAD stop silence ago.
func (c *controller) armBackchannel() {
	if len(c.policy) == 0 || c.rx.BackchannelPause >= c.tt.Hesitation {
		return
	}
	c.bcToken++
	tok := c.bcToken
	c.bcTimer = c.clk.AfterFunc(max(0, c.rx.BackchannelPause-c.tt.VADStop), func() {
		c.in.Post(inbox.Normal, backchannelDue{tok})
	})
}

func (c *controller) stopBackchannel() {
	if c.bcTimer == nil {
		return
	}
	c.bcToken++
	c.bcTimer.Stop()
	c.bcTimer = nil
}

// onBackchannelDue plays an autonomous backchannel in a confirmed
// mid-thought pause: the Turn is open, the turn detector judged it
// incomplete and the user is still silent.
func (c *controller) onBackchannelDue(token uint64) {
	if token != c.bcToken {
		return
	}
	c.bcTimer = nil
	t := c.turn
	if t == nil || t.speaking || t.endpointed || len(c.policy) == 0 {
		return
	}
	switch {
	case c.clk.Now().Sub(t.startedAt) < c.rx.TurnStartGuard:
		c.tracef("backchannel skipped: turn %s started under %dms ago", t.id, c.rx.TurnStartGuard.Milliseconds())
		return
	case c.cooling():
		c.tracef("backchannel skipped: cooldown")
		return
	case c.sounding != nil || c.active != nil || c.suspended:
		c.tracef("backchannel skipped: audio playing")
		return
	}
	for _, k := range c.policy {
		if pcm, ok := c.rx.Library.Pick(k, c.language, c.policyIntensity); ok {
			c.play(&cue{kind: k, intensity: c.policyIntensity}, pcm)
			return
		}
	}
	c.tracef("backchannel skipped: no policy kind available")
}
