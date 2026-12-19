package telemetry_test

import (
	"math"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"drkr.io/sorana/internal/telemetry"
	"drkr.io/sorana/internal/testsupport/replay"
)

func TestProbabilityBucket(t *testing.T) {
	for _, c := range []struct {
		p    float32
		ok   bool
		want string
	}{
		{0, false, "none"},
		{0, true, "0.0-0.1"},
		{0.1, true, "0.0-0.1"},
		{0.30, true, "0.2-0.3"},
		{0.31, true, "0.3-0.4"},
		{0.4, true, "0.3-0.4"},
		{0.45, true, "0.4-0.5"},
		{0.5, true, "0.4-0.5"},
		{1, true, "0.9-1.0"},
	} {
		if got := telemetry.ProbabilityBucket(c.p, c.ok); got != c.want {
			t.Errorf("ProbabilityBucket(%v, %t) = %q, want %q", c.p, c.ok, got, c.want)
		}
	}
}

// TestShadowSpeculation: without Agent Drafts, shadow speculation
// records what a Draft would have done. The first Turn's shadow Draft at
// 2050 ms, scored 0.40, is confirmed by the commit at 3500 ms: a hit that
// would have saved 1.45 s. The second Turn's, scored 0.45, is overtaken
// by later speech: a miss, one wasted Draft for that Turn.
func TestShadowSpeculation(t *testing.T) {
	r := record(t, replay.ShadowSpeculation(), nil)

	drafts := map[[2]string]int64{}
	if s, ok := r.metric(t, telemetry.MetricShadowDrafts).(metricdata.Sum[int64]); ok {
		for _, p := range s.DataPoints {
			pr, _ := p.Attributes.Value("probability")
			out, _ := p.Attributes.Value("outcome")
			drafts[[2]string{pr.AsString(), out.AsString()}] += p.Value
		}
	}
	want := map[[2]string]int64{{"0.3-0.4", "hit"}: 1, {"0.4-0.5", "miss"}: 1}
	if len(drafts) != len(want) || drafts[[2]string{"0.3-0.4", "hit"}] != 1 || drafts[[2]string{"0.4-0.5", "miss"}] != 1 {
		t.Errorf("shadow drafts %v, want %v", drafts, want)
	}

	saving, ok := r.histogram(t, telemetry.MetricShadowSaving, attribute.String("probability", "0.3-0.4"))
	if !ok || saving.Count != 1 || math.Abs(saving.Sum-1.45) > 1e-9 {
		t.Errorf("shadow saving count %d sum %v (%t), want one of 1.45 s", saving.Count, saving.Sum, ok)
	}

	wasted := map[string][2]int64{} // bucket: count, sum
	switch h := r.metric(t, telemetry.MetricShadowWasted).(type) {
	case metricdata.ExponentialHistogram[int64]:
		for _, p := range h.DataPoints {
			pr, _ := p.Attributes.Value("probability")
			wasted[pr.AsString()] = [2]int64{int64(p.Count), p.Sum}
		}
	case metricdata.Histogram[int64]:
		for _, p := range h.DataPoints {
			pr, _ := p.Attributes.Value("probability")
			wasted[pr.AsString()] = [2]int64{int64(p.Count), p.Sum}
		}
	default:
		t.Fatalf("%s is %T", telemetry.MetricShadowWasted, h)
	}
	// Each committed Turn is bucketed by its last score: 0.40, then 0.90.
	if len(wasted) != 2 || wasted["0.3-0.4"] != [2]int64{1, 0} || wasted["0.8-0.9"] != [2]int64{1, 1} {
		t.Errorf("shadow wasted %v, want 0.3-0.4: one Turn, 0; 0.8-0.9: one Turn, 1", wasted)
	}
}
