package telemetry

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// Shadow speculation metric names. Each carries the turn detector's score
// as a probability bucket (ProbabilityBucket); the draft counter also an
// outcome, hit or miss. Hit rate is hits over all shadow Drafts; the
// saving histogram gives the mean and p95 time a hit would have saved.
const (
	MetricShadowDrafts = "sorana.speculation.shadow.drafts"
	MetricShadowSaving = "sorana.speculation.shadow.saving"
	MetricShadowWasted = "sorana.speculation.shadow.wasted"
)

// Shadow Draft outcomes.
const (
	OutcomeHit  = "hit"
	OutcomeMiss = "miss"
)

// ProbabilityNone is the probability bucket of a Turn the turn detector
// never scored.
const ProbabilityNone = "none"

// ProbabilityBucket names the tenth p falls in, upper bound included:
// "0.4-0.5" for (0.4, 0.5]; ProbabilityNone when !ok.
func ProbabilityBucket(p float32, ok bool) string {
	if !ok {
		return ProbabilityNone
	}
	// The epsilon keeps a float32 tenth such as 0.4 in its own bucket.
	i := min(max(int(math.Ceil(float64(p)*10-1e-6))-1, 0), 9)
	return probabilityBuckets[i]
}

var probabilityBuckets = [10]string{
	"0.0-0.1", "0.1-0.2", "0.2-0.3", "0.3-0.4", "0.4-0.5",
	"0.5-0.6", "0.6-0.7", "0.7-0.8", "0.8-0.9", "0.9-1.0",
}

type specInstruments struct {
	drafts metric.Int64Counter
	saving metric.Float64Histogram
	wasted metric.Int64Histogram
}

func newSpecInstruments(m metric.Meter) (specInstruments, error) {
	var s specInstruments
	var e1, e2, e3 error
	s.drafts, e1 = m.Int64Counter(MetricShadowDrafts, metric.WithUnit("{draft}"),
		metric.WithDescription("Drafts shadow speculation would have offered, by outcome: hit (the commit confirmed it) or miss (a wasted dispatch)."))
	s.saving, e2 = m.Float64Histogram(MetricShadowSaving, metric.WithUnit("s"),
		metric.WithDescription("Time a confirmed shadow Draft would have saved: from the Draft to the commit."))
	s.wasted, e3 = m.Int64Histogram(MetricShadowWasted, metric.WithUnit("{draft}"),
		metric.WithDescription("Shadow Drafts wasted per committed Turn."))
	if err := errors.Join(e1, e2, e3); err != nil {
		return s, fmt.Errorf("speculation instruments: %w", err)
	}
	return s, nil
}

// ShadowDraft records a shadow Draft's outcome: a hit with the time it
// would have saved, or a miss.
func (s *Session) ShadowDraft(bucket string, hit bool, saving time.Duration) {
	if s == nil {
		return
	}
	ctx := context.Background()
	p := attribute.String("probability", bucket)
	outcome := OutcomeMiss
	if hit {
		outcome = OutcomeHit
		s.t.spec.saving.Record(ctx, saving.Seconds(), metric.WithAttributes(p))
	}
	s.t.spec.drafts.Add(ctx, 1, metric.WithAttributes(p, attribute.String("outcome", outcome)))
}

// ShadowTurn records a committed Turn's wasted shadow Drafts.
func (s *Session) ShadowTurn(bucket string, wasted int) {
	if s == nil {
		return
	}
	s.t.spec.wasted.Record(context.Background(), int64(wasted),
		metric.WithAttributes(attribute.String("probability", bucket)))
}
