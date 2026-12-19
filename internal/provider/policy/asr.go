package policy

import (
	"context"
	"errors"
	"time"

	"drkr.io/sorana/audio"
	"drkr.io/sorana/internal/clock"
	"drkr.io/sorana/internal/provider/perr"
	"drkr.io/sorana/internal/provider/transcribe"
	"drkr.io/sorana/provider"
)

// ASREntry is one ASR provider in a failover list: a batch provider, or
// a streaming one. Exactly one of Batch and Stream is set.
type ASREntry struct {
	Entry
	Batch transcribe.BatchTranscriber
	// Stream is a streaming wire protocol, VAD-gated with an idle close.
	Stream transcribe.StreamDialer
}

// ASROptions configures NewASR.
type ASROptions struct {
	// Entries is the failover list: the primary first, then the
	// alternatives in order. Paid alternatives are never picked.
	Entries []ASREntry
	Monitor *Monitor
	Clock   clock.Clock
	// Meter is the usage and budget hook; nil records nothing.
	Meter Meter
	// Batch configures each Session's batch stream.
	Batch transcribe.BatchOptions
	// Stream configures each Session's streaming ASR connection.
	Stream StreamOptions
}

// ASR is an ASR failover list under the reliability policy. It is a
// provider.TranscriberFactory.
type ASR struct {
	o ASROptions
}

// NewASR returns the policy for o's providers.
func NewASR(o ASROptions) (*ASR, error) {
	if len(o.Entries) == 0 || o.Monitor == nil || o.Clock == nil {
		return nil, errors.New("policy: ASR needs entries, a monitor and a clock")
	}
	for _, e := range o.Entries {
		if (e.Batch == nil) == (e.Stream == nil) {
			return nil, errors.New("policy: an ASR entry needs exactly one of a batch and a streaming provider")
		}
	}
	return &ASR{o: o}, nil
}

// Open opens a stream outside any Session on the provider picked now.
func (a *ASR) Open(ctx context.Context, sink func(provider.Transcript)) (provider.TranscribeStream, error) {
	return a.ForSession("").Open(ctx, sink)
}

// ForSession picks the Session's provider, which serves it to its end.
// A streaming provider's Transcriber is a provider.PartialTranscriber.
func (a *ASR) ForSession(id string) provider.Transcriber {
	e := a.pick()
	if e.Stream != nil {
		return &streamPolicy{a: a, e: e, session: id}
	}
	return transcribe.FromBatch(&batchPolicy{a: a, e: e, session: id}, a.o.Batch)
}

// pick returns the entry a new Session uses.
func (a *ASR) pick() ASREntry {
	entries := make([]Entry, len(a.o.Entries))
	for i, e := range a.o.Entries {
		entries[i] = e.Entry
	}
	return a.o.Entries[pick(a.o.Monitor, perr.ASR, entries)]
}

// batch picks the Session's provider, which must be a batch one.
func (a *ASR) batch(id string) *batchPolicy {
	return &batchPolicy{a: a, e: a.pick(), session: id}
}

// batchPolicy is one Session's pinned batch provider.
type batchPolicy struct {
	a       *ASR
	e       ASREntry
	session string
}

// errDeadline cancels a request that missed its deadline.
var errDeadline = errors.New("policy: deadline exceeded")

// Transcribe sends one segment under its deadline, retrying once after a
// connection error or 5xx while the deadline allows.
func (p *batchPolicy) Transcribe(ctx context.Context, req transcribe.BatchRequest) (string, error) {
	o, name := p.a.o, p.e.Name
	if o.Monitor.Exhausted(perr.ASR, name) || (o.Meter != nil && o.Meter.Spent(p.session, perr.ASR, name)) {
		return "", exhausted(perr.ASR, name)
	}
	d := time.Duration(len(req.PCM)) * time.Second / audio.InRate
	rctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	t := o.Clock.AfterFunc(BatchDeadline(d), func() { cancel(errDeadline) })
	defer t.Stop()
	for retry := false; ; retry = true {
		text, err := p.e.Batch.Transcribe(rctx, req)
		switch {
		case err == nil:
		case errors.Is(context.Cause(rctx), errDeadline):
			err = &perr.Error{Kind: perr.ASR, Provider: name, Class: perr.Timeout}
		case ctx.Err() != nil:
			return "", ctx.Err()
		case err != nil:
			err = stamp(err, perr.ASR, name)
		}
		if o.Meter != nil {
			o.Meter.Record(p.session, Event{Kind: perr.ASR, Provider: name, Audio: d, Retry: retry, Err: err})
		}
		if err == nil {
			return text, nil
		}
		if perr.Exhausting(err) {
			o.Monitor.Exhaust(perr.ASR, name)
		}
		// The retry shares the deadline: it is made only while the result
		// can still arrive in time.
		if retry || !perr.IsClass(err, perr.Transient) || rctx.Err() != nil {
			return "", err
		}
	}
}
