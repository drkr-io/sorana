package session

import (
	"time"
	"unicode"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/audio"
	"drkr.io/sorana/internal/inbox"
)

// Playback holds the playback settings. Zero fields take the defaults.
type Playback struct {
	// PlayoutAllowance is the delay assumed between publishing a frame
	// and the user hearing it, on top of half the SFU round-trip time.
	// Default 200 ms.
	PlayoutAllowance time.Duration
}

func (p Playback) withDefaults() Playback {
	if p.PlayoutAllowance <= 0 {
		p.PlayoutAllowance = 200 * time.Millisecond
	}
	return p
}

// ledgerSize bounds the Heard ledger: the controller keeps the Delivery
// stages of the most recent Responses only.
const ledgerSize = 16

// heardEntry is one Response's Delivery stages, in code points into its
// original text, and its Heard estimate.
type heardEntry struct {
	response                                     string
	generated, submitted, synthesised, published int
	heard                                        int
	heardSamples                                 int
	confidence                                   soranav1.HeardConfidence
}

// ledger is the Session's Heard ledger: the last ledgerSize ended
// Responses, oldest first.
type ledger struct {
	entries []heardEntry
}

func (l *ledger) add(e heardEntry) {
	if len(l.entries) == ledgerSize {
		copy(l.entries, l.entries[1:])
		l.entries = l.entries[:ledgerSize-1]
	}
	l.entries = append(l.entries, e)
}

// onOverlap ducks and pauses the active Response at the onset of speech
// during playback, under the same Generation, and (re)starts the
// false-interruption window.
func (c *controller) onOverlap() {
	c.overlapping, c.confirming = true, false
	c.tel.Overlap()
	r := c.active
	if r == nil || !r.started {
		c.spk.duck.Store(false)
		return
	}
	c.stopFalseInterruption()
	c.fiToken++
	tok := c.fiToken
	c.fiTimer = c.clk.AfterFunc(c.tt.FalseInterruption, func() {
		c.in.Post(inbox.Normal, falseInterruption{tok})
	})
	if r.overlap {
		c.tracef("speech during playback again: response %s stays paused", r.id)
		return
	}
	r.overlap = true
	c.tel.Ducked(r.id)
	c.tracef("speech during playback: response %s ducked and paused, generation %d", r.id, r.gen)
	if !r.agentPaused {
		c.pause(r)
	}
}

// onFalseInterruption ends the window: no Turn started, so the volume is
// restored and the same Generation resumes.
func (c *controller) onFalseInterruption(token uint64) {
	if token != c.fiToken {
		return
	}
	c.fiTimer = nil
	r := c.active
	if r == nil || !r.overlap {
		return
	}
	r.overlap = false
	c.spk.duck.Store(false)
	c.tracef("false interruption: response %s resumes, generation %d", r.id, r.gen)
	if !r.agentPaused {
		c.resume(r)
	}
}

// stopFalseInterruption cancels the window's timer; bumping the token
// makes an already-posted expiry stale.
func (c *controller) stopFalseInterruption() {
	if c.fiTimer == nil {
		return
	}
	c.fiToken++
	c.fiTimer.Stop()
	c.fiTimer = nil
}

// onPartial applies the word-count rule to a streaming ASR's partial
// transcript of speech during playback.
func (c *controller) onPartial(words int) {
	if !c.overlapping || c.confirming || c.active == nil || words < c.tt.InterruptionWords {
		return
	}
	c.confirming = true
	c.tracef("speech during playback reached %d words: interruption final", words)
	c.lis.in.Post(inbox.Normal, listenerEvent{cmd: cmdConfirm})
}

// playing returns the active Response if id names it or is empty.
func (c *controller) playing(id string) *response {
	r := c.active
	if r == nil || id != "" && id != r.id {
		return nil
	}
	return r
}

func (c *controller) onPlaybackPause(id string) {
	r := c.playing(id)
	if r == nil || !r.started || r.agentPaused {
		c.tracef("playback.pause with nothing speaking ignored")
		return
	}
	r.agentPaused = true
	c.tracef("response %s paused by agent", r.id)
	c.armPauseCap(r)
	if !r.overlap && !r.suspended {
		c.pause(r)
	}
}

func (c *controller) onPlaybackResume(id string) {
	r := c.playing(id)
	if r == nil || !r.agentPaused {
		c.tracef("playback.resume with nothing paused ignored")
		return
	}
	r.agentPaused = false
	c.tracef("response %s resumed by agent", r.id)
	c.stopPauseCap(r)
	if !r.overlap && !r.suspended {
		c.resume(r)
	}
}

func (c *controller) onPlaybackStop(id string) {
	r := c.playing(id)
	if r == nil {
		c.tracef("playback.stop with nothing playing ignored")
		return
	}
	c.tracef("response %s stopped by agent", r.id)
	c.end(r, soranav1.ResponseStateKind_RESPONSE_STATE_KIND_CANCELLED,
		soranav1.ResponseEndReason_RESPONSE_END_REASON_AGENT_CANCEL)
}

// pause holds r's audio in the speaker under its Generation.
func (c *controller) pause(r *response) {
	c.spk.in.Post(inbox.Normal, speakerEvent{cmd: spkPause, gen: r.gen})
	c.tel.Paused(r.id)
	r.state = soranav1.ResponseStateKind_RESPONSE_STATE_KIND_PAUSED
	c.emitState(r, soranav1.ResponseEndReason_RESPONSE_END_REASON_UNSPECIFIED)
}

// resume releases r's audio from where it stopped.
func (c *controller) resume(r *response) {
	c.spk.in.Post(inbox.Normal, speakerEvent{cmd: spkResume, gen: r.gen})
	r.state = soranav1.ResponseStateKind_RESPONSE_STATE_KIND_SPEAKING
	c.emitState(r, soranav1.ResponseEndReason_RESPONSE_END_REASON_UNSPECIFIED)
}

// onFlushed takes the speaker's final position for a flushed Generation
// and sends its Response's Delivery report.
func (c *controller) onFlushed(e playback) {
	c.tel.Silence()
	for i, r := range c.flushing {
		if r.gen == e.gen {
			c.flushing = append(c.flushing[:i], c.flushing[i+1:]...)
			r.published = max(r.published, e.samples)
			c.report(r)
			return
		}
	}
}

// report records r's Heard estimate in the ledger and sends its Delivery
// report.
func (c *controller) report(r *response) {
	c.discardUnpublished(r)
	e := c.estimate(r, false)
	c.ledger.add(e)
	rs := []rune(r.text.String())
	c.tracef("response %s heard %d of %d code points, %dms, %s", r.id, e.heard, e.generated,
		e.heardSamples*1000/audio.OutRate, confidenceName(e.confidence))
	c.emit(&soranav1.EngineMessage{Payload: &soranav1.EngineMessage_DeliveryReport{DeliveryReport: &soranav1.DeliveryReport{
		ResponseId:        r.id,
		GeneratedOffset:   uint64(e.generated),
		SubmittedOffset:   uint64(e.submitted),
		SynthesisedOffset: uint64(e.synthesised),
		PublishedOffset:   uint64(e.published),
		HeardOffset:       uint64(e.heard),
		HeardPrefix:       string(rs[:e.heard]),
		UnheardRemainder:  string(rs[e.heard:]),
		HeardMs:           uint64(e.heardSamples * 1000 / audio.OutRate),
		Confidence:        e.confidence,
	}}})
}

// estimate computes r's Delivery stages and Heard estimate. A completed
// Response was heard in full.
func (c *controller) estimate(r *response, completed bool) heardEntry {
	e := heardEntry{response: r.id, generated: int(r.runes)}
	for i := range r.written {
		e.submitted = r.segs[i].end
	}
	for i := 0; i < r.written && r.segs[i].done; i++ {
		e.synthesised = r.segs[i].end
	}
	if completed {
		e.published, e.heard = e.generated, e.generated
		e.heardSamples = r.published
		e.confidence = soranav1.HeardConfidence_HEARD_CONFIDENCE_COMPLETE
		return e
	}
	e.heardSamples = max(0, r.published-int(c.playoutDelay()*audio.OutRate/time.Second))
	rs := []rune(r.text.String())
	e.published, _ = r.textAt(rs, r.published)
	e.heard, e.confidence = r.textAt(rs, e.heardSamples)
	return e
}

// playoutDelay is the delay assumed between publishing a frame and the
// user hearing it: the playout allowance plus half the SFU round trip.
func (c *controller) playoutDelay() time.Duration {
	delay := c.pb.PlayoutAllowance
	if c.rtt != nil {
		delay += c.rtt.RTT() / 2
	}
	return delay
}

// textAt maps a position in r's audio to a code-point offset in rs, its
// original text. Within a Segment it uses the TTS's word timestamps when
// there are any; otherwise it interpolates over the Segment's audio and
// rounds down to a word boundary. A Segment whose audio is still arriving
// is assumed at least as long as r's complete Segments suggest, or as
// slowSpeech without any.
func (r *response) textAt(rs []rune, samples int) (int, soranav1.HeardConfidence) {
	interpolated := soranav1.HeardConfidence_HEARD_CONFIDENCE_INTERPOLATED
	base, off := 0, 0
	for i := range r.written {
		s := &r.segs[i]
		if s.silent {
			continue
		}
		if s.done && samples >= base+s.samples {
			base += s.samples
			off = s.end
			continue
		}
		pos := samples - base
		if len(s.words) > 0 {
			k := 0
			for _, w := range s.words {
				if w.Sample > pos {
					break
				}
				k = w.End
			}
			norm := []rune(s.text)
			n := countWords(norm[:min(max(k, 0), len(norm))])
			return nthWordEnd(rs, s.start, s.end, n), soranav1.HeardConfidence_HEARD_CONFIDENCE_TIMESTAMPED
		}
		total := s.samples
		if !s.done {
			total = max(total, (s.end-s.start)*r.samplesPerRune())
		}
		if total == 0 {
			return s.start, interpolated
		}
		at := s.start + int(int64(pos)*int64(s.end-s.start)/int64(total))
		return wordFloor(rs, s.start, at), interpolated
	}
	if r.done && r.final && r.written == len(r.segs) && off == len(rs) {
		return off, soranav1.HeardConfidence_HEARD_CONFIDENCE_COMPLETE
	}
	return off, interpolated
}

// slowSpeech is the speaking rate assumed for a Segment whose audio is
// still arriving when no earlier Segment's audio is complete: 10 code
// points a second, slow enough not to overstate what was heard.
const slowSpeech = 10

// samplesPerRune estimates how much audio a code point of r's text takes,
// from its Segments whose audio is complete.
func (r *response) samplesPerRune() int {
	samples, runes := 0, 0
	for i := range r.written {
		if s := &r.segs[i]; s.done && !s.silent {
			samples += s.samples
			runes += s.end - s.start
		}
	}
	if samples == 0 || runes == 0 {
		return audio.OutRate / slowSpeech
	}
	return samples / runes
}

// wordFloor returns the last word boundary in rs[start:at+1]: at itself
// if a word ends there, else the end of the last whole word, else start.
func wordFloor(rs []rune, start, at int) int {
	for p := at; p > start; p-- {
		if wordEnd(rs, p) {
			return p
		}
	}
	return start
}

// nthWordEnd returns where the nth word of rs[start:end] ends, or end if
// it has fewer words, or start for n = 0. Words are runs of non-space
// holding a letter or digit.
func nthWordEnd(rs []rune, start, end, n int) int {
	if n == 0 {
		return start
	}
	seen, speakable := 0, false
	for p := start; p < end; p++ {
		if !unicode.IsSpace(rs[p]) {
			speakable = speakable || unicode.IsLetter(rs[p]) || unicode.IsNumber(rs[p])
		}
		if wordEnd(rs, p+1) && p+1 <= end {
			if speakable {
				if seen++; seen == n {
					return p + 1
				}
			}
			speakable = false
		}
	}
	return end
}

// countWords counts runs of non-space holding a letter or digit.
func countWords(rs []rune) int {
	n, speakable := 0, false
	for p, r := range rs {
		if !unicode.IsSpace(r) {
			speakable = speakable || unicode.IsLetter(r) || unicode.IsNumber(r)
		}
		if wordEnd(rs, p+1) {
			if speakable {
				n++
			}
			speakable = false
		}
	}
	return n
}

// wordEnd reports whether a word ends just before rs[p].
func wordEnd(rs []rune, p int) bool {
	return p > 0 && !unicode.IsSpace(rs[p-1]) && (p == len(rs) || unicode.IsSpace(rs[p]))
}

func confidenceName(c soranav1.HeardConfidence) string {
	switch c {
	case soranav1.HeardConfidence_HEARD_CONFIDENCE_COMPLETE:
		return "complete"
	case soranav1.HeardConfidence_HEARD_CONFIDENCE_TIMESTAMPED:
		return "timestamped"
	default:
		return "interpolated"
	}
}
