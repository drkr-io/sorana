package usage

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
)

// Metric names. Provider counters carry provider.kind and provider.name,
// the token counter the model and token type; none carries a Session.
const (
	MetricRequests       = "sorana.usage.requests"
	MetricRetries        = "sorana.usage.retries"
	MetricErrors         = "sorana.usage.errors"
	MetricCancelled      = "sorana.usage.cancelled"
	MetricAudio          = "sorana.usage.audio"
	MetricAudioDuplicate = "sorana.usage.audio.duplicate"
	MetricCharacters     = "sorana.usage.characters"
	MetricCharsDuplicate = "sorana.usage.characters.duplicate"
	MetricSynthesized    = "sorana.usage.synthesized"
	MetricDiscarded      = "sorana.usage.discarded"
	MetricAgentTokens    = "sorana.usage.agent.tokens"
	MetricDrafts         = "sorana.usage.speculation.drafts"
)

type instruments struct {
	requests, retries, errors, cancelled  metric.Int64Counter
	chars, dupChars, tokens, drafts       metric.Int64Counter
	audio, dupAudio, synthesized, discard metric.Float64Counter

	mu    sync.Mutex
	attrs map[key]metric.MeasurementOption
}

func newInstruments(m metric.Meter) (*instruments, error) {
	if m == nil {
		m = noop.NewMeterProvider().Meter("")
	}
	var errs []error
	count := func(name, unit, desc string) metric.Int64Counter {
		c, err := m.Int64Counter(name, metric.WithUnit(unit), metric.WithDescription(desc))
		errs = append(errs, err)
		return c
	}
	secs := func(name, desc string) metric.Float64Counter {
		c, err := m.Float64Counter(name, metric.WithUnit("s"), metric.WithDescription(desc))
		errs = append(errs, err)
		return c
	}
	in := &instruments{
		requests:    count(MetricRequests, "{request}", "Provider requests, retries excluded."),
		retries:     count(MetricRetries, "{request}", "Provider retries."),
		errors:      count(MetricErrors, "{request}", "Failed provider requests."),
		cancelled:   count(MetricCancelled, "{request}", "Provider requests cancelled before they finished."),
		chars:       count(MetricCharacters, "{character}", "Code points sent to TTS, duplicates included."),
		dupChars:    count(MetricCharsDuplicate, "{character}", "Code points sent to TTS again by a retry."),
		tokens:      count(MetricAgentTokens, "{token}", "Agent-reported tokens."),
		drafts:      count(MetricDrafts, "{draft}", "Speculation Drafts, by outcome: offered, confirmed or discarded."),
		audio:       secs(MetricAudio, "Audio sent to ASR, duplicates included."),
		dupAudio:    secs(MetricAudioDuplicate, "Audio sent to ASR again, by a retry or streaming pre-roll."),
		synthesized: secs(MetricSynthesized, "Audio received from TTS."),
		discard:     secs(MetricDiscarded, "Paid audio thrown away: TTS audio never published, ASR audio whose transcript went unused."),
		attrs:       map[key]metric.MeasurementOption{},
	}
	if err := errors.Join(errs...); err != nil {
		return nil, fmt.Errorf("usage: %w", err)
	}
	return in, nil
}

func (in *instruments) attr(k key) metric.MeasurementOption {
	in.mu.Lock()
	defer in.mu.Unlock()
	o := in.attrs[k]
	if o == nil {
		o = metric.WithAttributeSet(attribute.NewSet(
			attribute.String("provider.kind", k.kind.String()), attribute.String("provider.name", k.name)))
		in.attrs[k] = o
	}
	return o
}

// record adds d to provider k's counters.
func (in *instruments) record(k key, d counts) {
	ctx, o := context.Background(), in.attr(k)
	for _, c := range []struct {
		c metric.Int64Counter
		n uint64
	}{{in.requests, d.requests}, {in.retries, d.retries}, {in.errors, d.errors}, {in.cancelled, d.cancelled},
		{in.chars, d.chars}, {in.dupChars, d.dupChars}} {
		if c.n > 0 {
			c.c.Add(ctx, int64(c.n), o)
		}
	}
	for _, c := range []struct {
		c metric.Float64Counter
		d time.Duration
	}{{in.audio, d.audio}, {in.dupAudio, d.dupAudio}, {in.synthesized, d.synthesized}, {in.discard, d.discard}} {
		if c.d > 0 {
			c.c.Add(ctx, c.d.Seconds(), o)
		}
	}
}

// recordTokens adds a usage.report to the token counter.
func (in *instruments) recordTokens(model string, d tokens) {
	ctx := context.Background()
	for _, t := range []struct {
		kind string
		n    uint64
	}{{"input", d.in}, {"output", d.out}, {"cache_read", d.cacheRead}, {"cache_write", d.cacheWrite}} {
		if t.n > 0 {
			in.tokens.Add(ctx, int64(t.n), metric.WithAttributes(
				attribute.String("model", model), attribute.String("type", t.kind)))
		}
	}
}
