package session

import (
	"errors"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/inbox"
	"drkr.io/sorana/internal/provider/perr"
)

// asrExpired: the Session stayed suspended with its ASR exhausted for
// Scheduling.ASRExhaustedEnd.
type asrExpired struct{ token uint64 }

// providerError tells the Agent a provider request failed. ref is the
// Turn (ASR) or Response (TTS) it affected; dropped reports that the
// Turn was dropped because nothing in it was transcribed.
func (c *controller) providerError(kind perr.Kind, err error, ref string, dropped bool) {
	m := &soranav1.ProviderError{Kind: providerKind(kind), RefId: ref, TurnDropped: dropped}
	var pe *perr.Error
	if errors.As(err, &pe) {
		m.Provider, m.Class, m.Code = pe.Provider, errorClass(pe.Class), pe.Code
		m.Status = uint32(max(pe.Status, 0))
	}
	c.emit(&soranav1.EngineMessage{Payload: &soranav1.EngineMessage_ProviderError{ProviderError: m}})
}

func providerKind(k perr.Kind) soranav1.ProviderKind {
	switch k {
	case perr.ASR:
		return soranav1.ProviderKind_PROVIDER_KIND_ASR
	case perr.TTS:
		return soranav1.ProviderKind_PROVIDER_KIND_TTS
	}
	return soranav1.ProviderKind_PROVIDER_KIND_UNSPECIFIED
}

func errorClass(c perr.Class) soranav1.ProviderErrorClass {
	switch c {
	case perr.Transient:
		return soranav1.ProviderErrorClass_PROVIDER_ERROR_CLASS_TRANSIENT
	case perr.RateLimited:
		return soranav1.ProviderErrorClass_PROVIDER_ERROR_CLASS_RATE_LIMITED
	case perr.Rejected:
		return soranav1.ProviderErrorClass_PROVIDER_ERROR_CLASS_REJECTED
	case perr.Protocol:
		return soranav1.ProviderErrorClass_PROVIDER_ERROR_CLASS_PROTOCOL
	case perr.Timeout:
		return soranav1.ProviderErrorClass_PROVIDER_ERROR_CLASS_TIMEOUT
	case perr.Exhausted:
		return soranav1.ProviderErrorClass_PROVIDER_ERROR_CLASS_EXHAUSTED
	}
	return soranav1.ProviderErrorClass_PROVIDER_ERROR_CLASS_UNSPECIFIED
}

// failSynthesis ends r as cancelled with reason failed after its synthesis
// failed with err. An exhausted TTS leaves the Session listening-only.
func (c *controller) failSynthesis(r *response, err error) {
	c.tracef("response %s synthesis failed", r.id)
	exhausted := perr.Exhausting(err) && !c.listeningOnly
	if exhausted {
		// Set first, so ending r starts no other Response.
		c.listeningOnly = true
	}
	c.providerError(perr.TTS, err, r.id, false)
	c.end(r, soranav1.ResponseStateKind_RESPONSE_STATE_KIND_CANCELLED,
		soranav1.ResponseEndReason_RESPONSE_END_REASON_FAILED)
	if exhausted {
		c.enterListeningOnly()
	}
}

// enterListeningOnly applies TTS exhaustion: the Session keeps
// transcribing, but every Response, pending or started later, ends as
// cancelled with reason failed. The provider stays pinned, so this lasts
// for the rest of the Session.
func (c *controller) enterListeningOnly() {
	c.tracef("session listening-only: tts exhausted")
	c.emitSessionState(soranav1.SessionStateKind_SESSION_STATE_KIND_LISTENING_ONLY,
		soranav1.SessionStateReason_SESSION_STATE_REASON_TTS_EXHAUSTED)
	for _, r := range append([]*response(nil), c.responses...) {
		c.end(r, soranav1.ResponseStateKind_RESPONSE_STATE_KIND_CANCELLED,
			soranav1.ResponseEndReason_RESPONSE_END_REASON_FAILED)
	}
	if c.rx.Sorry && c.ctx.Err() == nil {
		c.onNotice(noticeRequest{kind: noticeSorry})
	}
}

// dropUntranscribed drops t, whose segments all failed to transcribe: no
// turn.transcript follows, only a provider.error saying so.
func (c *controller) dropUntranscribed(t *turn, err error) {
	c.turn = nil
	if c.last == t {
		c.last = nil
	}
	c.lis.in.Post(inbox.Normal, listenerEvent{cmd: cmdTurnEnded, arg: t.segments[len(t.segments)-1].n})
	c.tracef("turn %s dropped: nothing transcribed", t.id)
	c.providerError(perr.ASR, err, t.id, true)
	c.startNext()
}

// asrExhausted applies ASR exhaustion: the open Turn is dropped, the
// listener stops taking audio, and the Session is suspended for the rest
// of its life. A Response already speaking finishes; then the sorry notice
// plays, and no other Response starts. The Agent may hang up; otherwise
// the Session ends after Scheduling.ASRExhaustedEnd.
func (c *controller) asrExhausted(err error) {
	if c.asrDown {
		return
	}
	c.asrDown = true
	if t := c.turn; t != nil {
		c.providerError(perr.ASR, err, t.id, true)
		c.tracef("turn %s dropped", t.id)
		c.discardTurn(t)
		c.turn = nil
		c.stopHesitation()
	} else {
		c.providerError(perr.ASR, err, "", false)
	}
	c.last = nil
	c.tracef("session suspended: asr exhausted")
	c.emitSessionState(soranav1.SessionStateKind_SESSION_STATE_KIND_SUSPENDED,
		soranav1.SessionStateReason_SESSION_STATE_REASON_ASR_EXHAUSTED)
	if !c.suspended && !c.grace.away {
		c.lis.in.Post(inbox.Normal, listenerEvent{cmd: cmdSuspend, arg: 1})
	}
	c.overlapping, c.confirming = false, false
	c.stopFalseInterruption()
	c.spk.duck.Store(false)
	if r := c.active; r != nil && r.overlap && !c.suspended {
		// No speech can confirm the interruption now: the Response
		// resumes.
		r.overlap = false
		if !r.agentPaused {
			c.resume(r)
		}
	}
	c.asrToken++
	tok := c.asrToken
	c.asrTimer = c.clk.AfterFunc(c.sched.ASRExhaustedEnd, func() {
		c.in.Post(inbox.Normal, asrExpired{tok})
	})
	c.onNotice(noticeRequest{kind: noticeSorry})
}

func (c *controller) onASRExpired(token uint64) {
	if token != c.asrToken || !c.asrDown {
		return
	}
	c.asrTimer = nil
	c.tracef("session ending: asr exhausted for %dms", c.sched.ASRExhaustedEnd.Milliseconds())
	c.emitSessionState(soranav1.SessionStateKind_SESSION_STATE_KIND_ENDING,
		soranav1.SessionStateReason_SESSION_STATE_REASON_ASR_EXHAUSTED_TIMEOUT)
	c.stop()
	c.shutdown()
}
