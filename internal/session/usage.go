package session

import (
	"time"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/audio"
	"drkr.io/sorana/internal/inbox"
	"drkr.io/sorana/internal/provider/perr"
	"drkr.io/sorana/internal/usage"
)

// usageDue is the usage.summary interval elapsing.
type usageDue struct{ token uint64 }

// samplesDuration is the duration of n samples of outbound audio.
func samplesDuration(n int) time.Duration {
	return time.Duration(n) * time.Second / audio.OutRate
}

// startUsage arms the first usage.summary.
func (c *controller) startUsage() {
	if c.usage == nil {
		return
	}
	tok := c.usageToken
	c.usageTimer = c.clk.AfterFunc(usage.SummaryEvery, func() {
		c.in.Post(inbox.Normal, usageDue{tok})
	})
}

// onUsageDue sends the periodic usage.summary and re-arms it.
func (c *controller) onUsageDue(token uint64) {
	if token != c.usageToken || c.usage == nil {
		return
	}
	c.emitUsage(false)
	c.usageTimer.Reset(usage.SummaryEvery)
}

// emitUsage sends the Session's usage.summary.
func (c *controller) emitUsage(final bool) {
	s := c.usage.Summary(final)
	c.tracef("usage summary final=%t", final)
	c.emit(&soranav1.EngineMessage{Payload: &soranav1.EngineMessage_UsageSummary{UsageSummary: s}})
}

// endUsage sends the final usage.summary and closes the Account. A second
// call does nothing.
func (c *controller) endUsage() {
	if c.usage == nil {
		return
	}
	c.usageToken++
	c.usageTimer.Stop()
	if t := c.turn; t != nil {
		c.discardTurn(t)
	}
	c.emitUsage(true)
	c.usage.Close()
	c.usage = nil
}

// onUsageReport takes the Agent's usage.report.
func (c *controller) onUsageReport(r *soranav1.UsageReport) {
	c.tracef("usage report model=%s input=%d output=%d", r.GetModel(), r.GetInputTokens(), r.GetOutputTokens())
	c.usage.Report(r)
}

// discardTurn records the transcribed audio of a Turn dropped before it
// committed as discarded.
func (c *controller) discardTurn(t *turn) {
	c.dropDrafts(t)
	var d time.Duration
	for _, s := range t.segments {
		if s.done && s.err == nil {
			d += s.audio
		}
	}
	c.usage.Discarded(perr.ASR, d)
}

// received is the audio synthesised for r so far.
func (r *response) received() int {
	n := 0
	for _, s := range r.segs {
		n += s.samples
	}
	return n
}

// discardUnpublished records r's synthesised audio that was never
// published as discarded.
func (c *controller) discardUnpublished(r *response) {
	c.usage.Discarded(perr.TTS, samplesDuration(r.received()-r.published))
}
