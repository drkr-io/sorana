package telemetry_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"drkr.io/sorana/internal/telemetry"
	"drkr.io/sorana/internal/testsupport/replay"
	"drkr.io/sorana/internal/testsupport/vclock"
)

const ms = time.Millisecond

// recorded is one replay's telemetry, read from in-memory exporters.
type recorded struct {
	spans   tracetest.SpanStubs
	metrics metricdata.ResourceMetrics
	log     string
}

func record(t *testing.T, s replay.Scenario, key []byte) recorded {
	t.Helper()
	spans := tracetest.NewInMemoryExporter()
	reader := sdkmetric.NewManualReader()
	var logs bytes.Buffer
	tel, err := telemetry.New(telemetry.Options{
		Log:           slog.New(telemetry.NewLogHandler(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}), key)),
		MetricReader:  reader,
		SpanProcessor: sdktrace.NewSimpleSpanProcessor(spans),
		ASR:           "fake-asr",
		TTS:           "fake-tts",
	})
	if err != nil {
		t.Fatal(err)
	}
	s.Telemetry = tel
	if _, err := replay.Run(s); err != nil {
		t.Fatal(err)
	}
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	// Shutdown resets the in-memory exporter.
	got := spans.GetSpans()
	if err := tel.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	return recorded{spans: got, metrics: rm, log: logs.String()}
}

func (r recorded) named(name string) tracetest.SpanStubs {
	var out tracetest.SpanStubs
	for _, s := range r.spans {
		if s.Name == name {
			out = append(out, s)
		}
	}
	return out
}

func (r recorded) metric(t *testing.T, name string) metricdata.Aggregation {
	t.Helper()
	for _, sm := range r.metrics.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name == name {
				return m.Data
			}
		}
	}
	return nil
}

// histogram returns the exponential histogram point of name whose
// attributes include want, in seconds.
func (r recorded) histogram(t *testing.T, name string, want ...attribute.KeyValue) (metricdata.ExponentialHistogramDataPoint[float64], bool) {
	t.Helper()
	data := r.metric(t, name)
	if data == nil {
		return metricdata.ExponentialHistogramDataPoint[float64]{}, false
	}
	h, ok := data.(metricdata.ExponentialHistogram[float64])
	if !ok {
		t.Fatalf("%s is %T, want an exponential histogram", name, data)
	}
	for _, p := range h.DataPoints {
		match := true
		for _, kv := range want {
			if v, ok := p.Attributes.Value(kv.Key); !ok || v != kv.Value {
				match = false
			}
		}
		if match {
			return p, true
		}
	}
	return metricdata.ExponentialHistogramDataPoint[float64]{}, false
}

func (r recorded) sum(t *testing.T, name string) int64 {
	t.Helper()
	data := r.metric(t, name)
	if data == nil {
		return 0
	}
	s, ok := data.(metricdata.Sum[int64])
	if !ok {
		t.Fatalf("%s is %T, want an int64 sum", name, data)
	}
	var n int64
	for _, p := range s.DataPoints {
		n += p.Value
	}
	return n
}

// events maps each checkpoint on a span to its offset into the replay.
func events(s tracetest.SpanStub) map[string]time.Duration {
	m := map[string]time.Duration{}
	for _, e := range s.Events {
		m[e.Name] = e.Time.Sub(vclock.Epoch)
	}
	return m
}

func attr(s tracetest.SpanStub, key string) attribute.Value {
	for _, kv := range s.Attributes {
		if string(kv.Key) == key {
			return kv.Value
		}
	}
	return attribute.Value{}
}

func wantSeconds(t *testing.T, what string, p metricdata.ExponentialHistogramDataPoint[float64], ok bool, count uint64, sum time.Duration) {
	t.Helper()
	if !ok {
		t.Fatalf("%s: no data point", what)
	}
	if p.Count != count || !near(p.Sum, sum.Seconds()) {
		t.Errorf("%s: count %d sum %.3fs, want count %d sum %.3fs", what, p.Count, p.Sum, count, sum.Seconds())
	}
}

func near(a, b float64) bool { return a-b < 1e-9 && b-a < 1e-9 }

// The echo replay: the user's last voiced frame ends at 3300 ms (VAD stop
// at 3600 ms, 300 ms later); the Turn commits when the second segment's
// transcript arrives at 3850 ms; the echo Agent starts its Response at
// 4250 ms; the TTS's first audio arrives 150 ms later and is published at
// once, at 4400 ms. The response latency is 1.1 s.
func TestEchoCheckpointsAndMetrics(t *testing.T) {
	r := record(t, replay.Echo(), []byte("salt"))

	turns := r.named("sorana.turn")
	if len(turns) != 1 {
		t.Fatalf("%d sorana.turn spans, want 1", len(turns))
	}
	turn := turns[0]
	if got := attr(turn, "session_id").AsString(); got != "s1" {
		t.Errorf("turn session_id %q, want s1", got)
	}
	if got := attr(turn, "answered").AsBool(); !got {
		t.Error("turn not marked answered")
	}
	for name, want := range map[string]time.Duration{
		telemetry.CheckpointVADOnset:      520 * ms,
		telemetry.CheckpointLastVoiced:    3300 * ms,
		telemetry.CheckpointVADStop:       3600 * ms,
		telemetry.CheckpointSmartTurn:     3600 * ms,
		telemetry.CheckpointASRFinal:      3850 * ms,
		telemetry.CheckpointCommit:        3850 * ms,
		telemetry.CheckpointAgentDispatch: 3850 * ms,
	} {
		if got, ok := events(turn)[name]; !ok || got != want {
			t.Errorf("turn checkpoint %s at %v (recorded %t), want %v", name, got, ok, want)
		}
	}

	resps := r.named("sorana.response")
	if len(resps) != 1 {
		t.Fatalf("%d sorana.response spans, want 1", len(resps))
	}
	resp := resps[0]
	if resp.Parent.TraceID() != turn.SpanContext.TraceID() || resp.Parent.SpanID() != turn.SpanContext.SpanID() {
		t.Error("sorana.response is not a child of its Turn's span")
	}
	if got := attr(resp, "state").AsString(); got != "completed" {
		t.Errorf("response state %q, want completed", got)
	}
	for name, want := range map[string]time.Duration{
		telemetry.CheckpointFirstDelta:     4250 * ms,
		telemetry.CheckpointFirstSegment:   4250 * ms,
		telemetry.CheckpointTTSFirstPCM:    4400 * ms,
		telemetry.CheckpointFirstPublished: 4400 * ms,
		// The 200 ms playout allowance; the fake transport reports no
		// round trip.
		telemetry.CheckpointHeardStart: 4600 * ms,
	} {
		if got, ok := events(resp)[name]; !ok || got != want {
			t.Errorf("response checkpoint %s at %v (recorded %t), want %v", name, got, ok, want)
		}
	}
	if n := len(r.named("sorana.provider.asr")); n != 2 {
		t.Errorf("%d sorana.provider.asr spans, want one per segment, 2", n)
	}
	if n := len(r.named("sorana.provider.tts")); n != 1 {
		t.Errorf("%d sorana.provider.tts spans, want 1", n)
	}

	p, ok := r.histogram(t, telemetry.MetricResponseLatency)
	wantSeconds(t, "response latency", p, ok, 1, 1100*ms)
	if n := r.sum(t, telemetry.MetricTurnsUnanswered); n != 0 {
		t.Errorf("%d unanswered Turns, want 0", n)
	}
	if n := r.sum(t, telemetry.MetricSessionsActive); n != 0 {
		t.Errorf("%d active Sessions after the replay, want 0", n)
	}
	for _, st := range []struct {
		stage string
		kv    []attribute.KeyValue
		count uint64
		sum   time.Duration
	}{
		// Two segments, each transcribed 250 ms after its VAD stop.
		{telemetry.StageASR, []attribute.KeyValue{attribute.String("provider.kind", "asr"), attribute.String("provider.name", "fake-asr")}, 2, 500 * ms},
		{telemetry.StageTurnDecision, nil, 1, 250 * ms},
		{telemetry.StageAgent, nil, 1, 400 * ms},
		{telemetry.StageSegmenter, nil, 1, 0},
		{telemetry.StageTTS, []attribute.KeyValue{attribute.String("provider.kind", "tts"), attribute.String("provider.name", "fake-tts")}, 1, 150 * ms},
		{telemetry.StagePlayout, nil, 1, 0},
	} {
		p, ok := r.histogram(t, telemetry.MetricStageDuration, append(st.kv, attribute.String("stage", st.stage))...)
		wantSeconds(t, "stage "+st.stage, p, ok, st.count, st.sum)
	}
}

// BargeIn: speech during an unsolicited Response from 2020 ms ducks and
// pauses it at once, so both interruption latencies are zero on the
// virtual clock; the interruption becomes Turn t1, whose onset is that
// speech's. The unsolicited Response is a trace of its own and counts
// toward no Turn.
func TestBargeInInterruption(t *testing.T) {
	r := record(t, replay.BargeIn(), []byte("salt"))

	p, ok := r.histogram(t, telemetry.MetricDuckLatency)
	wantSeconds(t, "duck latency", p, ok, 1, 0)
	p, ok = r.histogram(t, telemetry.MetricSilenceLatency)
	wantSeconds(t, "silence latency", p, ok, 1, 0)

	turns := r.named("sorana.turn")
	if len(turns) != 1 {
		t.Fatalf("%d sorana.turn spans, want 1", len(turns))
	}
	if got := events(turns[0])[telemetry.CheckpointVADOnset]; got != 2020*ms {
		t.Errorf("interrupting Turn onset at %v, want 2020ms", got)
	}
	for _, s := range r.named("sorana.response") {
		ev := events(s)
		if attr(s, "response_id").AsString() != "r1" {
			continue
		}
		if s.Parent.IsValid() {
			t.Error("unsolicited Response r1 has a parent span")
		}
		for name, want := range map[string]time.Duration{
			telemetry.CheckpointDuck:             2020 * ms,
			telemetry.CheckpointPause:            2020 * ms,
			telemetry.CheckpointCancel:           2520 * ms,
			telemetry.CheckpointPublisherSilence: 2520 * ms,
		} {
			if got, ok := ev[name]; !ok || got != want {
				t.Errorf("r1 checkpoint %s at %v (recorded %t), want %v", name, got, ok, want)
			}
		}
	}
	// Last voiced at 3200 ms, the answer published at 4300 ms.
	p, ok = r.histogram(t, telemetry.MetricResponseLatency)
	wantSeconds(t, "response latency", p, ok, 1, 1100*ms)
}

// The salt is created once, private to the owner, and reused, so a
// participant's pseudonym is stable across restarts.
func TestSaltPersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "log-salt")
	first, err := telemetry.LoadSalt(path)
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("salt mode %v, want 0600", fi.Mode().Perm())
	}
	again, err := telemetry.LoadSalt(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first, again) || len(first) != 32 {
		t.Errorf("salt changed across loads or is %d bytes", len(first))
	}
}

// Logs carry the correlation fields on every line, pseudonymise the
// Participant under the salt and never carry transcript or Response text.
func TestLogsHashIdentifiersAndCarryNoText(t *testing.T) {
	key := []byte("per-install salt")
	r := record(t, replay.Echo(), key)

	m := hmac.New(sha256.New, key)
	m.Write([]byte("caller"))
	pseudonym := hex.EncodeToString(m.Sum(nil)[:16])

	lines := strings.Split(strings.TrimSpace(r.log), "\n")
	if len(lines) < 3 {
		t.Fatalf("%d log lines, want session start, turn, response and session end:\n%s", len(lines), r.log)
	}
	sawParticipant, sawTrace := false, false
	for _, l := range lines {
		for _, text := range []string{"hello", "there", "how are you", "caller"} {
			if strings.Contains(l, text) {
				t.Errorf("log line carries %q: %s", text, l)
			}
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(l), &rec); err != nil {
			t.Fatalf("log line is not JSON: %s", l)
		}
		for _, k := range []string{"session_id", "turn_id", "response_id", "trace_id", "span_id"} {
			if _, ok := rec[k]; !ok {
				t.Errorf("log line lacks %s: %s", k, l)
			}
		}
		if rec["session_id"] != "s1" {
			t.Errorf("log line session_id %v, want s1: %s", rec["session_id"], l)
		}
		if p, ok := rec["participant"]; ok {
			sawParticipant = true
			if p != pseudonym {
				t.Errorf("participant logged as %v, want its keyed hash %s", p, pseudonym)
			}
		}
		if rec["msg"] == "turn committed" && rec["turn_id"] == "t1" && len(rec["trace_id"].(string)) == 32 {
			sawTrace = true
		}
	}
	if !sawParticipant {
		t.Error("no log line identifies the participant")
	}
	if !sawTrace {
		t.Error("the turn commit line lacks turn t1's trace_id")
	}
}
