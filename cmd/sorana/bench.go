package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"slices"
	"text/tabwriter"
	"time"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"drkr.io/sorana/internal/telemetry"
	"drkr.io/sorana/internal/testsupport/replay"
)

// bench replays every scenario and a long conversation on the virtual
// clock and prints the latency the engine adds, from the telemetry
// checkpoints. Provider and Agent latencies are scripted, so they are
// subtracted; no provider is contacted.
func bench(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("sorana bench", flag.ContinueOnError)
	fs.SetOutput(stderr)
	duration := fs.Duration("duration", time.Hour, "virtual length of the long conversation")
	if err := parse(fs, args); err != nil {
		return err
	}
	if *duration < 0 {
		_, _ = fmt.Fprintln(stderr, "sorana bench: -duration must not be negative")
		return errUsage
	}
	scenarios := replay.Scenarios()
	err := report(stdout, fmt.Sprintf("%d replay scenarios", len(scenarios)), func(tel *telemetry.Telemetry) error {
		for _, n := range scenarios {
			sc := n.New()
			sc.Telemetry = tel
			if _, err := replay.Run(sc); err != nil {
				return fmt.Errorf("scenario %s: %w", n.Name, err)
			}
		}
		return nil
	})
	if err != nil || *duration == 0 {
		return err
	}
	_, _ = fmt.Fprintln(stdout)
	return report(stdout, fmt.Sprintf("%v conversation", *duration), func(tel *telemetry.Telemetry) error {
		c := replay.Conversation(*duration)
		c.Telemetry = tel
		_, err := c.Run()
		return err
	})
}

// report measures run and prints its latencies under title.
func report(w io.Writer, title string, run func(*telemetry.Telemetry) error) error {
	start := time.Now()
	l, err := measure(run)
	if err != nil {
		return fmt.Errorf("%s: %w", title, err)
	}
	_, _ = fmt.Fprintf(w, "%s, replayed in %v: %d Turns answered, %d unanswered\n",
		title, time.Since(start).Round(time.Millisecond), len(l.total), l.unanswered)
	return l.print(w)
}

// latencies are the per-Turn and per-interruption latencies of a bench.
type latencies struct {
	// total runs from a Turn's last voiced frame to its answer's first
	// published frame; engine is total less the ASR, Agent and TTS time
	// on that path.
	total, engine []time.Duration
	// Engine stages: VAD hangover (last voiced frame to VAD stop), the
	// turn decision less any wait for ASR, the segmenter, and playout.
	hangover, decision, segmenter, playout []time.Duration
	// duck and silence are the interruption latencies, from the onset of
	// speech during playback.
	duck, silence histogram
	unanswered    int64
}

// measure runs fn with a Telemetry that records into memory and returns
// the latencies its checkpoints show.
func measure(fn func(*telemetry.Telemetry) error) (latencies, error) {
	spans := tracetest.NewInMemoryExporter()
	reader := sdkmetric.NewManualReader()
	tel, err := telemetry.New(telemetry.Options{
		MetricReader:  reader,
		SpanProcessor: sdktrace.NewSimpleSpanProcessor(spans),
		Version:       version,
	})
	if err != nil {
		return latencies{}, err
	}
	ctx := context.Background()
	runErr := fn(tel)
	var rm metricdata.ResourceMetrics
	collectErr := reader.Collect(ctx, &rm)
	// Shutdown resets the in-memory exporter.
	stubs := spans.GetSpans()
	if err := errors.Join(runErr, collectErr, tel.Shutdown(ctx)); err != nil {
		return latencies{}, err
	}
	l := fromSpans(stubs)
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch m.Name {
			case telemetry.MetricDuckLatency:
				l.duck = histogramOf(m.Data)
			case telemetry.MetricSilenceLatency:
				l.silence = histogramOf(m.Data)
			case telemetry.MetricTurnsUnanswered:
				if s, ok := m.Data.(metricdata.Sum[int64]); ok {
					for _, p := range s.DataPoints {
						l.unanswered += p.Value
					}
				}
			}
		}
	}
	return l, nil
}

// fromSpans pairs every answered Turn with the Response that answered it
// and splits its response latency at the checkpoints.
func fromSpans(stubs tracetest.SpanStubs) latencies {
	type key struct {
		trace trace.TraceID
		id    string
	}
	responses := map[key]tracetest.SpanStub{}
	for _, s := range stubs {
		if s.Name == "sorana.response" {
			responses[key{s.SpanContext.TraceID(), attrString(s, "response_id")}] = s
		}
	}
	var l latencies
	for _, t := range stubs {
		by := attrString(t, "answered_by")
		if t.Name != "sorana.turn" || by == "" {
			continue
		}
		r, ok := responses[key{t.SpanContext.TraceID(), by}]
		if !ok {
			continue
		}
		published, ok := lastEvent(r, telemetry.CheckpointFirstPublished, never)
		if !ok {
			continue
		}
		commit, _ := lastEvent(t, telemetry.CheckpointCommit, published)
		dispatch, _ := lastEvent(t, telemetry.CheckpointAgentDispatch, published)
		stop, _ := lastEvent(t, telemetry.CheckpointVADStop, commit)
		voiced, _ := lastEvent(t, telemetry.CheckpointLastVoiced, commit)
		final, hasFinal := lastEvent(t, telemetry.CheckpointASRFinal, commit)
		delta, _ := lastEvent(r, telemetry.CheckpointFirstDelta, published)
		segment, _ := lastEvent(r, telemetry.CheckpointFirstSegment, published)
		pcm, _ := lastEvent(r, telemetry.CheckpointTTSFirstPCM, published)

		total := published.Sub(voiced)
		asr := time.Duration(0)
		if hasFinal {
			asr = min(max(final.Sub(stop), 0), commit.Sub(stop))
		}
		agent := max(delta.Sub(dispatch), 0)
		tts := max(pcm.Sub(segment), 0)
		l.total = append(l.total, total)
		l.engine = append(l.engine, total-asr-agent-tts)
		l.hangover = append(l.hangover, stop.Sub(voiced))
		l.decision = append(l.decision, commit.Sub(stop)-asr)
		l.segmenter = append(l.segmenter, max(segment.Sub(delta), 0))
		l.playout = append(l.playout, published.Sub(pcm))
	}
	return l
}

// never is later than any checkpoint.
var never = time.Unix(math.MaxInt64/2, 0)

// lastEvent returns the time of the last checkpoint name on s no later
// than before.
func lastEvent(s tracetest.SpanStub, name string, before time.Time) (time.Time, bool) {
	var at time.Time
	ok := false
	for _, e := range s.Events {
		if e.Name == name && !e.Time.After(before) && (!ok || e.Time.After(at)) {
			at, ok = e.Time, true
		}
	}
	return at, ok
}

func attrString(s tracetest.SpanStub, key string) string {
	for _, kv := range s.Attributes {
		if string(kv.Key) == key {
			return kv.Value.AsString()
		}
	}
	return ""
}

// histogram is an exponential histogram point, in seconds.
type histogram struct {
	count, zero uint64
	scale       int32
	offset      int32
	buckets     []uint64
}

func histogramOf(data metricdata.Aggregation) histogram {
	h, ok := data.(metricdata.ExponentialHistogram[float64])
	if !ok || len(h.DataPoints) == 0 {
		return histogram{}
	}
	p := h.DataPoints[0]
	return histogram{count: p.Count, zero: p.ZeroCount, scale: p.Scale, offset: p.PositiveBucket.Offset, buckets: p.PositiveBucket.Counts}
}

// quantile returns the upper bound of the bucket holding the q-quantile;
// at the scales recorded it is within a microsecond.
func (h histogram) quantile(q float64) time.Duration {
	rank := rankOf(q, int(h.count))
	seen := h.zero
	if uint64(rank) <= seen {
		return 0
	}
	base := math.Exp2(math.Exp2(-float64(h.scale)))
	for i, n := range h.buckets {
		if seen += n; uint64(rank) <= seen {
			upper := math.Pow(base, float64(int(h.offset)+i+1))
			return time.Duration(upper * float64(time.Second)).Round(time.Microsecond)
		}
	}
	return 0
}

// rankOf is the 1-based nearest rank of quantile q among n values.
func rankOf(q float64, n int) int {
	return max(1, int(math.Ceil(q*float64(n))))
}

// quantile is the nearest-rank q-quantile of sorted.
func quantile(sorted []time.Duration, q float64) time.Duration {
	return sorted[rankOf(q, len(sorted))-1]
}

var quantiles = []float64{0.50, 0.95, 0.99}

func (l latencies) print(w io.Writer) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', tabwriter.AlignRight)
	_, _ = fmt.Fprintln(tw, "latency\tn\tp50\tp95\tp99\t")
	for _, row := range []struct {
		name string
		d    []time.Duration
	}{
		{"engine-added response", l.engine},
		{"  vad hangover", l.hangover},
		{"  turn decision", l.decision},
		{"  segmenter", l.segmenter},
		{"  playout", l.playout},
		{"response (with providers)", l.total},
	} {
		_, _ = fmt.Fprintf(tw, "%s\t%d\t", row.name, len(row.d))
		sorted := slices.Sorted(slices.Values(row.d))
		for _, q := range quantiles {
			if len(sorted) == 0 {
				_, _ = fmt.Fprint(tw, "-\t")
				continue
			}
			_, _ = fmt.Fprintf(tw, "%v\t", quantile(sorted, q))
		}
		_, _ = fmt.Fprintln(tw)
	}
	for _, row := range []struct {
		name string
		h    histogram
	}{
		{"interrupt to duck", l.duck},
		{"interrupt to silence", l.silence},
	} {
		_, _ = fmt.Fprintf(tw, "%s\t%d\t", row.name, row.h.count)
		for _, q := range quantiles {
			if row.h.count == 0 {
				_, _ = fmt.Fprint(tw, "-\t")
				continue
			}
			_, _ = fmt.Fprintf(tw, "%v\t", row.h.quantile(q))
		}
		_, _ = fmt.Fprintln(tw)
	}
	return tw.Flush()
}
