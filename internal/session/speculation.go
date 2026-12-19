package session

import (
	"context"
	"strings"
	"time"
	"unicode"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/audio"
	"drkr.io/sorana/internal/inbox"
	"drkr.io/sorana/internal/provider/perr"
	"drkr.io/sorana/internal/telemetry"
	"drkr.io/sorana/provider"
)

// Speculation holds the speculation settings. Real speculation (Drafts
// sent to the Agent) is off unless Enabled, MaxDrafts is non-zero, the
// Agent announced the "drafts" feature (Config.Drafts) and a turn
// detector is configured. Shadow speculation runs whenever the Session
// has telemetry: it evaluates the same trigger and per-Turn cap, compares
// text in memory and exports only metrics, never contacting the Agent.
type Speculation struct {
	// Enabled turns real speculation on, within the budgets below.
	Enabled bool
	// MaxDrafts caps the Drafts offered in the Session; once reached,
	// speculation is off for the Session. Zero keeps real speculation
	// off.
	MaxDrafts int
	// MaxDiscardedDrafts caps the Drafts discarded in the Session; once
	// reached, speculation is off for the Session. Zero is unlimited.
	MaxDiscardedDrafts int
	// MaxDraftsPerTurn caps the Drafts offered for one Turn, one live
	// at a time. Default 1.
	MaxDraftsPerTurn int
	// PLow is the lower bound of the trigger band: a Draft is offered
	// only when the turn detector's score is in (PLow, TurnTaking.EndOfTurn].
	// Default 0.3.
	PLow float32
	// Presynthesize pre-synthesises the first Segment of a Response to a
	// Draft while it waits for confirmation, under PresynthesizeCap of
	// buffered audio. Audio thrown away counts as discarded work.
	Presynthesize bool
	// PresynthesizeCap bounds the pre-synthesised audio held for one
	// Response; past it, pre-synthesis is abandoned and the Response is
	// synthesised when it starts. Default 5 s.
	PresynthesizeCap time.Duration
	// DaySpent, if set, reports whether a per-day Draft cap is spent, in
	// which case no Draft is offered. It is asked at each Draft decision.
	DaySpent func() bool
}

func (s Speculation) withDefaults() Speculation {
	if s.MaxDraftsPerTurn <= 0 {
		s.MaxDraftsPerTurn = 1
	}
	if s.PLow <= 0 {
		s.PLow = 0.3
	}
	if s.PresynthesizeCap <= 0 {
		s.PresynthesizeCap = 5 * time.Second
	}
	return s
}

// draft is a Draft offered to the Agent or, in shadow mode, one that
// would have been.
type draft struct {
	turn     string
	revision uint64
	// norm is the Draft's normalised text.
	norm string
	// segments is how many of the Turn's segments the Draft covers.
	segments int
	at       time.Time
	// bucket is the turn detector's score as a telemetry bucket.
	bucket string
}

// turnSpec is a Turn's speculation counts.
type turnSpec struct {
	// drafts and shadowDrafts count the Turn's real and shadow Drafts;
	// shadowWasted its shadow Drafts discarded.
	drafts, shadowDrafts, shadowWasted int
}

// speculation is the controller's speculation state.
type speculation struct {
	cfg Speculation
	// on: real speculation is the Session's effective capability and has
	// not been switched off by a budget.
	on bool
	// offered and discarded count the Session's real Drafts.
	offered, discarded int
	// live is the live real Draft; shadow the live shadow Draft.
	live, shadow *draft
	// confirmedTurn and confirmedRev name the last confirmed Draft, for a
	// response.start to it that arrives after the commit.
	confirmedTurn string
	confirmedRev  uint64
}

func newSpeculation(cfg Config) speculation {
	s := cfg.Speculation.withDefaults()
	return speculation{cfg: s, on: s.Enabled && s.MaxDrafts > 0 && cfg.Drafts && cfg.Turn != nil}
}

// presynthesized is one chunk of a held Response's pre-synthesised first
// Segment.
type presynthesized struct {
	p     *presynth
	pcm   []int16
	words []provider.WordMark
	final bool
	err   error
}

// presynth is a held Response's pre-synthesis of its first Segment.
type presynth struct {
	cancel  context.CancelFunc
	chunks  []presynthesized
	samples int
	// done: the last chunk arrived. failed: pre-synthesis was abandoned;
	// the Response is synthesised when it starts.
	done, failed bool
}

// normalize folds text for Draft comparison: case, punctuation and
// spacing are ignored.
func normalize(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	space := false
	for _, r := range s {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			if space && b.Len() > 0 {
				b.WriteByte(' ')
			}
			space = false
			b.WriteRune(unicode.ToLower(r))
		case unicode.IsSpace(r):
			space = true
		}
	}
	return b.String()
}

// scoreBucket is t's latest turn-detector score as a telemetry bucket.
func scoreBucket(t *turn) string {
	for i := len(t.segments) - 1; i >= 0; i-- {
		if s := t.segments[i]; s.scored {
			return telemetry.ProbabilityBucket(s.score, true)
		}
	}
	return telemetry.ProbabilityBucket(0, false)
}

// draftText is the text of t's segments, all transcribed without error;
// false if any is missing or failed, or the text is empty.
func draftText(t *turn) (string, bool) {
	parts := make([]string, 0, len(t.segments))
	for _, s := range t.segments {
		if !s.done || s.err != nil {
			return "", false
		}
		if s.text != "" {
			parts = append(parts, s.text)
		}
	}
	if len(parts) == 0 {
		return "", false
	}
	return strings.Join(parts, " "), true
}

// speculate offers a Draft of t, and records a shadow one, when the
// transcript of its segment i made the trigger hold: t is still open and
// uncommitted, no speech followed the segment, and the turn detector
// scored its VAD stop in (PLow, EndOfTurn].
func (c *controller) speculate(t *turn, i int) {
	if c.turn != t || t.endpointed || t.speaking || t.reopened || i != len(t.segments)-1 ||
		!c.detector || !c.smartTurn {
		return
	}
	s := t.segments[i]
	if !s.scored || s.score <= c.spec.cfg.PLow || s.score > c.tt.EndOfTurn {
		return
	}
	text, ok := draftText(t)
	if !ok {
		return
	}
	d := draft{turn: t.id, norm: normalize(text), segments: len(t.segments), at: c.clk.Now(),
		bucket: telemetry.ProbabilityBucket(s.score, true)}
	if c.tel != nil && c.spec.shadow == nil && t.spec.shadowDrafts < c.spec.cfg.MaxDraftsPerTurn {
		t.spec.shadowDrafts++
		sh := d
		c.spec.shadow = &sh
	}
	c.offer(t, text, d)
}

// offer sends t's Draft to the Agent, within the budgets.
func (c *controller) offer(t *turn, text string, d draft) {
	sp := &c.spec
	if !sp.on || sp.live != nil || t.spec.drafts >= sp.cfg.MaxDraftsPerTurn {
		return
	}
	if sp.offered >= sp.cfg.MaxDrafts {
		c.speculationOff("max_drafts reached")
		return
	}
	if sp.cfg.DaySpent != nil && sp.cfg.DaySpent() {
		c.tracef("turn %s draft skipped: daily draft cap reached", t.id)
		return
	}
	t.revision++
	t.spec.drafts++
	sp.offered++
	d.revision = t.revision
	sp.live = &d
	c.usage.DraftOffered()
	c.tracef("turn %s draft revision %d offered (%d this session)", t.id, d.revision, sp.offered)
	c.emit(&soranav1.EngineMessage{Payload: &soranav1.EngineMessage_TurnDraft{TurnDraft: &soranav1.TurnDraft{
		TurnId:              t.id,
		Revision:            d.revision,
		Text:                text,
		ParticipantIdentity: c.participant,
	}}})
}

// speculationOff ends real speculation for the Session.
func (c *controller) speculationOff(why string) {
	if !c.spec.on {
		return
	}
	c.spec.on = false
	c.tracef("speculation off for the session: %s", why)
}

// draftSegment checks t's live Drafts against the transcript of its
// segment i: a non-empty segment the Draft does not cover discards it.
func (c *controller) draftSegment(t *turn, i int) {
	s := t.segments[i]
	if s.text == "" {
		return
	}
	if sh := c.spec.shadow; sh != nil && sh.turn == t.id && i >= sh.segments {
		c.shadowMiss(t)
	}
	if d := c.spec.live; d != nil && d.turn == t.id && i >= d.segments {
		c.discardDraft("later speech")
	}
}

func (c *controller) shadowMiss(t *turn) {
	c.tel.ShadowDraft(c.spec.shadow.bucket, false, 0)
	c.spec.shadow = nil
	t.spec.shadowWasted++
}

// discardDraft discards the live Draft: Responses held for it end as
// cancelled with reason draft_mismatch.
func (c *controller) discardDraft(why string) {
	sp := &c.spec
	d := sp.live
	sp.live = nil
	sp.discarded++
	c.usage.DraftDiscarded()
	c.tracef("turn %s draft revision %d discarded: %s", d.turn, d.revision, why)
	for _, r := range append([]*response(nil), c.responses...) {
		if r.held && r.turnID == d.turn && r.draftRev == d.revision {
			c.end(r, soranav1.ResponseStateKind_RESPONSE_STATE_KIND_CANCELLED,
				soranav1.ResponseEndReason_RESPONSE_END_REASON_DRAFT_MISMATCH)
		}
	}
	if sp.cfg.MaxDiscardedDrafts > 0 && sp.discarded >= sp.cfg.MaxDiscardedDrafts {
		c.speculationOff("max_discarded_drafts reached")
	}
}

// settleDrafts compares t's live Drafts with its committed text and
// returns the confirmed Draft revision, or zero. A confirmed Draft's held
// Responses become playable and their TTL starts.
func (c *controller) settleDrafts(t *turn, text string, gap bool) uint64 {
	norm := ""
	if !gap {
		norm = normalize(text)
	}
	if c.tel != nil {
		if sh := c.spec.shadow; sh != nil && sh.turn == t.id {
			if !gap && norm == sh.norm {
				c.tel.ShadowDraft(sh.bucket, true, c.clk.Now().Sub(sh.at))
				c.spec.shadow = nil
			} else {
				c.shadowMiss(t)
			}
		}
		c.tel.ShadowTurn(scoreBucket(t), t.spec.shadowWasted)
	}
	d := c.spec.live
	if d == nil || d.turn != t.id {
		return 0
	}
	if gap || norm != d.norm {
		c.discardDraft("committed text differs")
		return 0
	}
	c.spec.live = nil
	c.spec.confirmedTurn, c.spec.confirmedRev = t.id, d.revision
	c.usage.DraftConfirmed()
	c.tracef("turn %s draft revision %d confirmed", t.id, d.revision)
	for _, r := range c.responses {
		if r.held && r.turnID == t.id && r.draftRev == d.revision {
			r.held = false
			if r.ttl > 0 {
				c.armTTL(r, r.ttl)
			}
		}
	}
	return d.revision
}

// dropDrafts discards t's live Drafts when t is dropped without a commit.
func (c *controller) dropDrafts(t *turn) {
	if sh := c.spec.shadow; sh != nil && sh.turn == t.id {
		c.shadowMiss(t)
	}
	if d := c.spec.live; d != nil && d.turn == t.id {
		c.discardDraft("turn dropped")
	}
}

// holdDraft takes a response.start with a draft_revision. A Response to
// the live Draft is held pending and unplayable; one to the Draft its
// Turn's commit confirmed plays like any reply; any other ends as
// cancelled with reason draft_mismatch. It reports whether it handled r.
func (c *controller) holdDraft(r *response, m *soranav1.ResponseStart) bool {
	rev := m.GetDraftRevision()
	if rev == 0 {
		return false
	}
	r.draftRev = rev
	sp := &c.spec
	switch {
	case sp.live != nil && sp.live.turn == r.turnID && sp.live.revision == rev:
		r.held = true
		if ttl := m.GetTtlMs(); ttl > 0 {
			r.ttl = time.Duration(min(ttl, maxTTLms)) * time.Millisecond
		}
		c.tracef("response %s held for turn %s draft revision %d", r.id, r.turnID, rev)
		return true
	case sp.confirmedTurn == r.turnID && sp.confirmedRev == rev && r.turnID == c.committed:
		return false
	}
	c.tracef("response %s answers no live draft", r.id)
	c.end(r, soranav1.ResponseStateKind_RESPONSE_STATE_KIND_CANCELLED,
		soranav1.ResponseEndReason_RESPONSE_END_REASON_DRAFT_MISMATCH)
	return true
}

// presynthesize opens the pre-synthesis of a held Response's first
// Segment once it is cut, if pre-synthesis is on.
func (c *controller) presynthesize(r *response) {
	if !c.spec.cfg.Presynthesize || !r.held || r.pre != nil || c.listeningOnly || c.ctx.Err() != nil {
		return
	}
	k := firstSpoken(r)
	if k < 0 {
		return
	}
	ctx, cancel := context.WithCancel(c.ctx)
	p := &presynth{cancel: cancel}
	r.pre = p
	stream, err := c.tts.Open(ctx, func(s provider.Synthesis) {
		c.in.Post(inbox.Normal, presynthesized{p: p, pcm: s.PCM, words: s.Words, final: s.Final, err: s.Err})
	})
	if err == nil {
		var dropped int
		s := &r.segs[k]
		dropped, err = stream.Write(s.text, s.exprs)
		c.dropExpressions(r, dropped)
		if err == nil {
			err = stream.Close()
		}
	}
	if err != nil {
		c.tracef("response %s pre-synthesis failed", r.id)
		c.dropPresynth(r)
		return
	}
	c.tracef("response %s pre-synthesis of its first segment opened", r.id)
}

// firstSpoken is the index of r's first Segment with something to speak,
// or -1 while none is cut.
func firstSpoken(r *response) int {
	for i := range r.segs {
		if !r.segs[i].silent {
			return i
		}
	}
	return -1
}

func (c *controller) onPresynthesized(e presynthesized) {
	var r *response
	for _, x := range c.responses {
		if x.pre == e.p {
			r = x
			break
		}
	}
	if r == nil || e.p.failed {
		c.discardPresynthesized(len(e.pcm))
		return
	}
	p := e.p
	if e.err != nil {
		c.tracef("response %s pre-synthesis failed", r.id)
		c.dropPresynth(r)
		return
	}
	p.chunks = append(p.chunks, e)
	p.samples += len(e.pcm)
	if p.samples > int(c.spec.cfg.PresynthesizeCap*audio.OutRate/time.Second) {
		c.tracef("response %s pre-synthesis over the buffered-audio cap: abandoned", r.id)
		c.dropPresynth(r)
		return
	}
	if e.final {
		p.done = true
		c.tracef("response %s first segment pre-synthesised", r.id)
	}
}

// discardPresynthesized records n samples of pre-synthesised audio as
// received and thrown away.
func (c *controller) discardPresynthesized(n int) {
	if n == 0 {
		return
	}
	d := samplesDuration(n)
	c.usage.Synthesized(d)
	c.usage.Discarded(perr.TTS, d)
}

// dropPresynth abandons r's pre-synthesis and throws its audio away; r is
// synthesised in full when it starts.
func (c *controller) dropPresynth(r *response) {
	p := r.pre
	if p == nil || p.failed {
		return
	}
	p.failed = true
	p.cancel()
	if !p.done {
		c.usage.Cancelled(perr.TTS)
	}
	c.discardPresynthesized(p.samples)
	p.chunks, p.samples = nil, 0
}

// usePresynth hands r's pre-synthesised first Segment to the speaker
// under r's new Generation, as the audio of its first write. It reports
// whether that was all of r's audio, so no synthesis needs to open.
// Incomplete pre-synthesis is abandoned.
func (c *controller) usePresynth(r *response) bool {
	p := r.pre
	if p == nil || p.failed {
		return false
	}
	if !p.done {
		c.dropPresynth(r)
		return false
	}
	k := firstSpoken(r)
	whole := r.done
	for i := k + 1; i < len(r.segs); i++ {
		if !r.segs[i].silent {
			whole = false
		}
	}
	r.pre = &presynth{failed: true, done: true}
	r.written, r.base = k+1, 1
	if whole {
		r.written = len(r.segs)
	}
	for i, ch := range p.chunks {
		final := whole && i == len(p.chunks)-1
		c.onSynthesized(synthesized{
			response: r.id, gen: r.gen, segment: 0, samples: len(ch.pcm), words: ch.words, final: final,
		})
		c.spk.in.Post(inbox.Normal, speakerEvent{cmd: spkChunk, chunk: chunk{response: r.id, gen: r.gen, pcm: ch.pcm, final: final}})
	}
	c.tracef("response %s plays its pre-synthesised first segment", r.id)
	return whole
}
