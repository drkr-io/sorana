// Package telemetry is Sorana's observability: latency checkpoints on the
// injected Clock, one OpenTelemetry trace per Turn, the named metrics, and
// slog JSON logs with pseudonymised identifiers. Export is OTLP/HTTP push
// only and off unless configured; histograms are exponential, in seconds.
// No transcript or Response text reaches a span, metric or log line.
package telemetry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// Metric names.
const (
	MetricResponseLatency = "sorana.turn.response_latency"
	MetricTurnsUnanswered = "sorana.turns.unanswered"
	MetricDuckLatency     = "sorana.interrupt.duck_latency"
	MetricSilenceLatency  = "sorana.interrupt.silence_latency"
	MetricStageDuration   = "sorana.stage.duration"
	MetricSessionsActive  = "sorana.sessions.active"
	MetricSessionsReject  = "sorana.sessions.rejected"
	MetricFramesDropped   = "sorana.audio.frames_dropped"
	MetricEventsCoalesced = "sorana.agent.events_coalesced"
	MetricDegradedMode    = "sorana.degraded_mode"
)

// Stages of sorana.stage.duration.
const (
	// StageTurnDecision runs from the last VAD stop to the commit.
	StageTurnDecision = "turn_decision"
	// StageASR runs from a segment's VAD stop to its final transcript.
	StageASR = "asr"
	// StageAgent runs from agent dispatch to the Turn's first
	// response.delta.
	StageAgent = "agent"
	// StageSegmenter runs from a Response's first delta to its first
	// speakable Segment submitted to the TTS.
	StageSegmenter = "segmenter"
	// StageTTS runs from the first Segment submitted to the first PCM.
	StageTTS = "tts"
	// StagePlayout runs from the first PCM to the first published frame.
	StagePlayout = "playout"
)

// Options configures a Telemetry.
type Options struct {
	// Log receives Session log lines; nil discards them. Wrap its handler
	// with NewLogHandler.
	Log *slog.Logger
	// MetricReader collects metrics; nil records none.
	MetricReader sdkmetric.Reader
	// SpanProcessor receives finished spans; nil records none.
	SpanProcessor sdktrace.SpanProcessor
	// ASR and TTS name the configured providers, for stage metrics.
	ASR, TTS string
	// Version is the service.version resource attribute.
	Version string
}

// Telemetry holds the exporters and instruments every Session shares. A
// nil *Telemetry records nothing.
type Telemetry struct {
	log    *slog.Logger
	tracer trace.Tracer
	mp     *sdkmetric.MeterProvider
	tp     *sdktrace.TracerProvider

	responseLatency metric.Float64Histogram
	unanswered      metric.Int64Counter
	duckLatency     metric.Float64Histogram
	silenceLatency  metric.Float64Histogram
	stage           metric.Float64Histogram
	sessionsActive  metric.Int64UpDownCounter
	sessionsReject  metric.Int64Counter
	framesDropped   metric.Int64Counter
	eventsCoalesced metric.Int64Counter
	degraded        metric.Int64Gauge
	spec            specInstruments

	// stageAttrs holds each stage's attribute set, built once.
	stageAttrs map[string]metric.RecordOption
}

// New builds a Telemetry from explicit readers and processors; tests pass
// in-memory ones. Every histogram is exponential.
func New(o Options) (*Telemetry, error) {
	res := resource.NewSchemaless(
		attribute.String("service.name", "sorana"),
		attribute.String("service.version", o.Version),
	)
	mopts := []sdkmetric.Option{
		sdkmetric.WithResource(res),
		sdkmetric.WithView(sdkmetric.NewView(
			sdkmetric.Instrument{Kind: sdkmetric.InstrumentKindHistogram},
			sdkmetric.Stream{Aggregation: sdkmetric.AggregationBase2ExponentialHistogram{MaxSize: 160, MaxScale: 20}},
		)),
	}
	if o.MetricReader != nil {
		mopts = append(mopts, sdkmetric.WithReader(o.MetricReader))
	}
	topts := []sdktrace.TracerProviderOption{sdktrace.WithResource(res), sdktrace.WithSampler(sdktrace.AlwaysSample())}
	if o.SpanProcessor != nil {
		topts = append(topts, sdktrace.WithSpanProcessor(o.SpanProcessor))
	}
	log := o.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	t := &Telemetry{
		log: log,
		mp:  sdkmetric.NewMeterProvider(mopts...),
		tp:  sdktrace.NewTracerProvider(topts...),
	}
	t.tracer = t.tp.Tracer("drkr.io/sorana")
	m := t.mp.Meter("drkr.io/sorana")
	var errs []error
	hist := func(name, desc string) metric.Float64Histogram {
		h, err := m.Float64Histogram(name, metric.WithUnit("s"), metric.WithDescription(desc))
		errs = append(errs, err)
		return h
	}
	count := func(name, unit, desc string) metric.Int64Counter {
		c, err := m.Int64Counter(name, metric.WithUnit(unit), metric.WithDescription(desc))
		errs = append(errs, err)
		return c
	}
	t.responseLatency = hist(MetricResponseLatency, "From a Turn's last voiced frame to the first published frame of its first non-filler Response.")
	t.duckLatency = hist(MetricDuckLatency, "From the onset of speech during playback to the duck.")
	t.silenceLatency = hist(MetricSilenceLatency, "From the onset of speech during playback to publisher silence.")
	t.stage = hist(MetricStageDuration, "Duration of one latency stage.")
	t.unanswered = count(MetricTurnsUnanswered, "{turn}", "Committed Turns no non-filler Response was published for.")
	t.sessionsReject = count(MetricSessionsReject, "{session}", "Sessions refused at the Session cap.")
	t.framesDropped = count(MetricFramesDropped, "{frame}", "Outbound audio frames dropped.")
	t.eventsCoalesced = count(MetricEventsCoalesced, "{event}", "Agent events coalesced.")
	var err error
	t.sessionsActive, err = m.Int64UpDownCounter(MetricSessionsActive, metric.WithUnit("{session}"), metric.WithDescription("Running Sessions."))
	errs = append(errs, err)
	t.degraded, err = m.Int64Gauge(MetricDegradedMode, metric.WithDescription("1 while local inference runs without ONNX Runtime."))
	errs = append(errs, err)
	t.spec, err = newSpecInstruments(m)
	errs = append(errs, err)
	if err := errors.Join(errs...); err != nil {
		return nil, fmt.Errorf("telemetry: %w", err)
	}

	t.stageAttrs = map[string]metric.RecordOption{}
	for _, s := range []struct{ stage, kind, name string }{
		{StageTurnDecision, "", ""},
		{StageASR, "asr", o.ASR},
		{StageAgent, "", ""},
		{StageSegmenter, "", ""},
		{StageTTS, "tts", o.TTS},
		{StagePlayout, "", ""},
	} {
		kv := []attribute.KeyValue{attribute.String("stage", s.stage)}
		if s.kind != "" {
			kv = append(kv, attribute.String("provider.kind", s.kind), attribute.String("provider.name", s.name))
		}
		t.stageAttrs[s.stage] = metric.WithAttributeSet(attribute.NewSet(kv...))
	}
	t.degraded.Record(context.Background(), 0)
	return t, nil
}

// Meter returns the meter other packages create their instruments on;
// nil for a nil Telemetry.
func (t *Telemetry) Meter() metric.Meter {
	if t == nil {
		return nil
	}
	return t.mp.Meter("drkr.io/sorana")
}

// OTLP configures OTLP/HTTP push.
type OTLP struct {
	// Endpoint is the collector's base URL; traces go to /v1/traces and
	// metrics to /v1/metrics under it. The standard
	// OTEL_EXPORTER_OTLP_HEADERS variables still apply.
	Endpoint string
	// Interval is the metric push interval; zero means 60 s.
	Interval time.Duration
}

// Setup builds a Telemetry that pushes over OTLP/HTTP, or exports nothing
// when otlp is nil. Shutdown flushes and stops the exporters.
func Setup(ctx context.Context, otlp *OTLP, o Options) (*Telemetry, error) {
	if otlp == nil {
		return New(o)
	}
	traces, err := url.JoinPath(otlp.Endpoint, "v1/traces")
	if err != nil {
		return nil, fmt.Errorf("telemetry: %w", err)
	}
	metrics, err := url.JoinPath(otlp.Endpoint, "v1/metrics")
	if err != nil {
		return nil, fmt.Errorf("telemetry: %w", err)
	}
	se, err := otlptracehttp.New(ctx, otlptracehttp.WithEndpointURL(traces))
	if err != nil {
		return nil, fmt.Errorf("telemetry: trace exporter: %w", err)
	}
	me, err := otlpmetrichttp.New(ctx, otlpmetrichttp.WithEndpointURL(metrics))
	if err != nil {
		_ = se.Shutdown(ctx)
		return nil, fmt.Errorf("telemetry: metric exporter: %w", err)
	}
	var ropts []sdkmetric.PeriodicReaderOption
	if otlp.Interval > 0 {
		ropts = append(ropts, sdkmetric.WithInterval(otlp.Interval))
	}
	o.MetricReader = sdkmetric.NewPeriodicReader(me, ropts...)
	o.SpanProcessor = sdktrace.NewBatchSpanProcessor(se)
	t, err := New(o)
	if err != nil {
		_ = o.MetricReader.Shutdown(ctx)
		_ = o.SpanProcessor.Shutdown(ctx)
	}
	return t, err
}

// Shutdown flushes pending spans and metrics and stops the exporters.
func (t *Telemetry) Shutdown(ctx context.Context) error {
	if t == nil {
		return nil
	}
	return errors.Join(t.tp.Shutdown(ctx), t.mp.Shutdown(ctx))
}

// SessionRejected counts a Session refused at the Session cap.
func (t *Telemetry) SessionRejected() {
	if t == nil {
		return
	}
	t.sessionsReject.Add(context.Background(), 1)
}

// EventsCoalesced counts n Agent events coalesced on the Agent stream.
func (t *Telemetry) EventsCoalesced(n int) {
	if t == nil || n <= 0 {
		return
	}
	t.eventsCoalesced.Add(context.Background(), int64(n))
}

// SetDegraded reports whether local inference runs in degraded mode,
// without ONNX Runtime.
func (t *Telemetry) SetDegraded(on bool) {
	if t == nil {
		return
	}
	var v int64
	if on {
		v = 1
	}
	t.degraded.Record(context.Background(), v)
}

func (t *Telemetry) recordStage(stage string, d time.Duration) {
	t.stage.Record(context.Background(), d.Seconds(), t.stageAttrs[stage])
}
