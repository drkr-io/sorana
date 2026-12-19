package timeline

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"sync"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/audio"
	"drkr.io/sorana/expression"
	"drkr.io/sorana/internal/clock"
	"drkr.io/sorana/internal/provider/policy"
	"drkr.io/sorana/provider"
	"drkr.io/sorana/transport"
)

// truncatedReserve is room kept under the cap for the truncation marker.
const truncatedReserve = 64

// Recorder writes one Session's timeline. Its methods are safe for
// concurrent use; on a nil Recorder they record nothing and the wrappers
// return what they are given. Writing stops at the size cap or on the
// first write error.
type Recorder struct {
	clk     clock.Clock
	t0      time.Time
	onError func(error)
	// unregister removes the Recorder from its Store's meter routing.
	unregister func()

	mu     sync.Mutex
	f      *os.File
	w      *bufio.Writer
	n, max int64
	stop   bool // truncated, failed or closed
	closed bool

	// Guarded by mu as well.
	speech    bool
	lastFrame time.Duration
	frames    bool
	rtt       time.Duration
	rttSeen   bool
	streams   int
}

func newRecorder(f *os.File, clk clock.Clock, h Header, maxBytes int64, onError func(error)) *Recorder {
	r := &Recorder{clk: clk, t0: h.Start, onError: onError, f: f, w: bufio.NewWriterSize(f, 64<<10), max: maxBytes}
	r.mu.Lock()
	r.write(h)
	r.mu.Unlock()
	return r
}

func (r *Recorder) now() time.Duration { return r.clk.Now().Sub(r.t0) }

// record stamps e with the current time and writes it.
func (r *Recorder) record(e Event) {
	if r == nil {
		return
	}
	at := r.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	e.At = at
	r.write(e)
}

// write appends v as one line, or the truncation marker once v would
// pass the cap. r.mu is held.
func (r *Recorder) write(v any) {
	if r.stop {
		return
	}
	b, err := json.Marshal(v)
	if err != nil {
		r.fail(err)
		return
	}
	if r.n+int64(len(b))+1 > r.max-truncatedReserve {
		b, _ = json.Marshal(Event{At: r.now(), Kind: KindTruncated})
		r.stop = true
	}
	b = append(b, '\n')
	if _, err := r.w.Write(b); err != nil {
		r.fail(err)
		return
	}
	r.n += int64(len(b))
}

func (r *Recorder) fail(err error) {
	r.stop = true
	if r.onError != nil {
		r.onError(err)
	}
}

// Close records the end of the Session and closes the file. Later calls
// do nothing.
func (r *Recorder) Close() {
	if r == nil {
		return
	}
	at := r.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	r.closed = true
	if r.unregister != nil {
		r.unregister()
	}
	if r.frames {
		r.write(Event{At: r.lastFrame, Kind: KindFrames})
	}
	r.write(Event{At: at, Kind: KindEnd})
	r.stop = true
	err := r.w.Flush()
	if cerr := r.f.Close(); err == nil {
		err = cerr
	}
	if err != nil && r.onError != nil {
		r.onError(err)
	}
}

// AgentMessage records an Agent message reaching the Session.
func (r *Recorder) AgentMessage(m *soranav1.AgentMessage) {
	if r != nil {
		r.message(KindAgent, m)
	}
}

func (r *Recorder) message(k Kind, m proto.Message) {
	red, shapes := Redact(m)
	b, err := protojson.Marshal(red)
	if err != nil {
		r.mu.Lock()
		r.fail(err)
		r.mu.Unlock()
		return
	}
	r.record(Event{Kind: k, Msg: b, Shapes: shapes})
}

// Participant records a remote participant identity joining or leaving.
func (r *Recorder) Participant(identity string, left bool) {
	r.record(Event{Kind: KindParticipant, Identity: identity, Left: left})
}

// Notice records a local notice request.
func (r *Recorder) Notice(kind string) {
	r.record(Event{Kind: KindNotice, Notice: kind})
}

// CallEnded records the call ending outside Sorana with reason.
func (r *Recorder) CallEnded(reason soranav1.SessionStateReason) {
	r.record(Event{Kind: KindCallEnded, Reason: reason.String()})
}

// Shutdown records the daemon shutting the Session down.
func (r *Recorder) Shutdown() {
	r.record(Event{Kind: KindShutdown})
}

// Connection records a change of the Agent's connection.
func (r *Recorder) Connection(c Connection) {
	r.record(Event{Kind: KindConnection, Connection: c})
}

// meter records a provider request the reliability policy metered.
func (r *Recorder) meter(e policy.Event) {
	r.record(Event{
		Kind: KindMeter, ProviderKind: e.Kind, Provider: e.Provider, Audio: e.Audio, Chars: e.Chars,
		Retry: e.Retry, Duplicate: e.Duplicate, Err: FailureOf(e.Err),
	})
}

// DraftsSpent wraps the Session's per-day Draft cap check (nil for none)
// to record each time it reports the cap spent.
func (r *Recorder) DraftsSpent(next func() bool) func() bool {
	if r == nil || next == nil {
		return next
	}
	return func() bool {
		spent := next()
		if spent {
			r.record(Event{Kind: KindDraftsSpent})
		}
		return spent
	}
}

// Agent wraps the Session's engine-to-Agent sink to record each message.
func (r *Recorder) Agent(next func(*soranav1.EngineMessage)) func(*soranav1.EngineMessage) {
	if r == nil {
		return next
	}
	return func(m *soranav1.EngineMessage) {
		r.message(KindEmit, m)
		next(m)
	}
}

// Trace wraps the controller's decision-line sink (nil for none) to record
// each line. Lines carry no text.
func (r *Recorder) Trace(next func(string)) func(string) {
	if r == nil {
		return next
	}
	return func(l string) {
		r.record(Event{Kind: KindTrace, Line: l})
		if next != nil {
			next(l)
		}
	}
}

// VAD wraps v to record each change of its verdict, speech being a score
// of at least threshold, and the time of the last scored frame.
func (r *Recorder) VAD(v provider.VAD, threshold float32) provider.VAD {
	if r == nil {
		return v
	}
	return recordedVAD{v, threshold, r}
}

type recordedVAD struct {
	provider.VAD
	threshold float32
	r         *Recorder
}

func (v recordedVAD) Speech(f audio.Frame) float32 {
	p := v.VAD.Speech(f)
	speech := p >= v.threshold
	r := v.r
	at := r.now()
	r.mu.Lock()
	r.lastFrame, r.frames = at, true
	changed := speech != r.speech
	r.speech = speech
	if changed {
		r.write(Event{At: at, Kind: KindVAD, Speech: speech})
	}
	r.mu.Unlock()
	return p
}

// Turn wraps d (nil for none) to record its scores.
func (r *Recorder) Turn(d provider.TurnDetector) provider.TurnDetector {
	if r == nil || d == nil {
		return d
	}
	r.record(Event{Kind: KindTurn})
	return recordedTurn{d, r}
}

type recordedTurn struct {
	provider.TurnDetector
	r *Recorder
}

func (d recordedTurn) EndOfTurn(pcm []int16) (float32, error) {
	s, err := d.TurnDetector.EndOfTurn(pcm)
	d.r.record(Event{Kind: KindScore, Score: s, Err: FailureOf(err)})
	return s, err
}

// ASR wraps t to record its results.
func (r *Recorder) ASR(t provider.Transcriber) provider.Transcriber {
	if r == nil {
		return t
	}
	p, ok := t.(provider.PartialTranscriber)
	return recordedASR{t, ok && p.Partials(), r}
}

type recordedASR struct {
	provider.Transcriber
	partials bool
	r        *Recorder
}

func (a recordedASR) Partials() bool { return a.partials }

func (a recordedASR) Open(ctx context.Context, sink func(provider.Transcript)) (provider.TranscribeStream, error) {
	a.r.record(Event{Kind: KindASR, Partials: a.partials})
	return a.Transcriber.Open(ctx, func(t provider.Transcript) {
		sh := ShapeOf(t.Text)
		a.r.record(Event{
			Kind: KindTranscript, Segment: t.Segment, Partial: t.Partial, Endpoint: t.Endpoint,
			Language: t.Language, Err: FailureOf(t.Err), Text: &sh, Audio: t.Audio,
		})
		sink(t)
	})
}

// TTS wraps s to record each synthesis: the text written, as Shapes, and
// the audio chunks, as sizes.
func (r *Recorder) TTS(s provider.Synthesizer) provider.Synthesizer {
	if r == nil {
		return s
	}
	return recordedTTS{s, r}
}

type recordedTTS struct {
	provider.Synthesizer
	r *Recorder
}

func (t recordedTTS) Open(ctx context.Context, sink func(provider.Synthesis)) (provider.SynthesisStream, error) {
	r := t.r
	r.mu.Lock()
	n := r.streams
	r.streams++
	r.mu.Unlock()
	st, err := t.Synthesizer.Open(ctx, func(s provider.Synthesis) {
		e := Event{Kind: KindSynthesis, Stream: n, Samples: len(s.PCM), Final: s.Final, Err: FailureOf(s.Err), Segment: s.Segment}
		for _, w := range s.Words {
			e.Marks = append(e.Marks, Mark{End: w.End, Sample: w.Sample})
		}
		r.record(e)
		sink(s)
	})
	r.record(Event{Kind: KindTTSOpen, Stream: n, Err: FailureOf(err)})
	if err != nil {
		return nil, err
	}
	return recordedStream{st, n, r}, nil
}

type recordedStream struct {
	provider.SynthesisStream
	n int
	r *Recorder
}

func (s recordedStream) Write(t string, exprs []expression.Placement) (int, error) {
	d, err := s.SynthesisStream.Write(t, exprs)
	sh := ShapeOf(t)
	s.r.record(Event{Kind: KindTTSWrite, Stream: s.n, Text: &sh, Dropped: d, Err: FailureOf(err)})
	return d, err
}

func (s recordedStream) Close() error {
	err := s.SynthesisStream.Close()
	s.r.record(Event{Kind: KindTTSClose, Stream: s.n, Err: FailureOf(err)})
	return err
}

// Transport wraps t so the round-trip times the Session reads are
// recorded when they change. A Transport without RTT is returned as is.
func (r *Recorder) Transport(t transport.Transport) transport.Transport {
	if r == nil {
		return t
	}
	if rr, ok := t.(transport.RTTReporter); ok {
		return recordedTransport{t, rr, r}
	}
	return t
}

type recordedTransport struct {
	transport.Transport
	rtt transport.RTTReporter
	r   *Recorder
}

func (t recordedTransport) RTT() time.Duration {
	d := t.rtt.RTT()
	r := t.r
	at := r.now()
	r.mu.Lock()
	if !r.rttSeen || d != r.rtt {
		r.rtt, r.rttSeen = d, true
		r.write(Event{At: at, Kind: KindRTT, RTT: d})
	}
	r.mu.Unlock()
	return d
}
