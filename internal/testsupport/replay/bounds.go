package replay

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/audio"
	"drkr.io/sorana/internal/clock"
	"drkr.io/sorana/internal/core"
	"drkr.io/sorana/internal/provider/transcribe"
	"drkr.io/sorana/internal/session"
	"drkr.io/sorana/internal/telemetry"
	"drkr.io/sorana/internal/testsupport/echoagent"
	"drkr.io/sorana/internal/testsupport/fake"
	"drkr.io/sorana/internal/testsupport/vclock"
	"drkr.io/sorana/provider"
)

// Call is a long Session on the virtual clock. Its inbound audio repeats
// one cycle and nothing is captured, so an hours-long call holds no more
// than the Session itself does. Every committed Turn is transcribed as
// "hello there" and scored as complete, and the echo Agent answers it.
type Call struct {
	// Cycle is the inbound 16 kHz audio, repeated for the whole call.
	Cycle    []int16
	Duration time.Duration

	ASRLatency   time.Duration
	AgentLatency time.Duration
	// TTS configures the fake synthesiser; its Clock is set by Run.
	TTS fake.TTS
	// Telemetry, if set, records the call's checkpoints.
	Telemetry *telemetry.Telemetry

	// Sample, if set, is called every Every of virtual time, and once at
	// the end, while every Session goroutine is idle.
	Every  time.Duration
	Sample func(at time.Duration, s *session.Session)
}

// CallResult counts a Call's provider and Agent traffic.
type CallResult struct {
	// ASRRequests and Syntheses count transcriptions and TTS streams
	// opened.
	ASRRequests, Syntheses int
	// Messages counts engine-to-Agent messages by payload field name,
	// such as "turn_transcript".
	Messages map[string]int
	// States counts response.state messages by state.
	States map[soranav1.ResponseStateKind]int
	// Published counts outbound frames.
	Published int
}

// Silence is a call in which the user never speaks.
func Silence(d time.Duration) Call {
	var in fake.Fixture
	in.Silence(time.Second)
	return Call{Cycle: in.PCM(), Duration: d}
}

// Conversation is a call that repeats a 12 s exchange: the user speaks,
// the echo Response plays, the user interrupts it with a second Turn,
// whose Response plays to completion before the next cycle.
func Conversation(d time.Duration) Call {
	var in fake.Fixture
	in.Speech(1500 * time.Millisecond).
		Silence(3 * time.Second).
		Speech(800 * time.Millisecond).
		Silence(6700 * time.Millisecond)
	return Call{
		Cycle:        in.PCM(),
		Duration:     d,
		ASRLatency:   200 * time.Millisecond,
		AgentLatency: 300 * time.Millisecond,
		TTS: fake.TTS{
			FramesPerRune: 10,
			ChunkFrames:   25,
			FirstAudio:    150 * time.Millisecond,
			ChunkEvery:    300 * time.Millisecond,
		},
	}
}

// Run plays the call.
func (c Call) Run() (CallResult, error) {
	tr := vclock.NewTracker()
	clk := vclock.New(tr)
	asr := &countingASR{latency: c.ASRLatency, sleep: clk.Sleep}
	tts := c.TTS
	tts.Clock = clk
	syn := &countingTTS{tts: &tts}
	eng, err := core.New(core.Config{
		Clock:     clk,
		VAD:       fake.VAD{Threshold: 500},
		Turn:      completeTurn{},
		ASR:       transcribe.FromBatch(asr, transcribe.BatchOptions{Counter: tr}),
		TTS:       syn,
		Counter:   tr,
		Telemetry: c.Telemetry,
	})
	if err != nil {
		return CallResult{}, err
	}
	tp := &loopTransport{clk: clk, cycle: c.Cycle}
	agent := echoagent.New(clk, c.AgentLatency)
	res := CallResult{Messages: map[string]int{}, States: map[soranav1.ResponseStateKind]int{}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sess, err := eng.NewSession(ctx, core.SessionConfig{
		ID:          "s1",
		Participant: "caller",
		Transport:   tp,
		// Called on the controller goroutine; res is read after the
		// Session has ended.
		Agent: func(m *soranav1.EngineMessage) {
			pm := m.ProtoReflect()
			if f := pm.WhichOneof(pm.Descriptor().Oneofs().ByName("payload")); f != nil {
				res.Messages[string(f.Name())]++
			}
			if st := m.GetResponseState(); st != nil {
				res.States[st.GetState()]++
			}
			agent.Deliver(m)
		},
	})
	if err != nil {
		return CallResult{}, err
	}
	agent.Connect(sess.Send)

	var runErr error
	if c.Sample != nil && c.Every > 0 {
		var at time.Duration
		for at+c.Every <= c.Duration && runErr == nil {
			runErr = clk.RunFor(c.Every)
			at += c.Every
			if runErr == nil {
				c.Sample(at, sess)
			}
		}
		if runErr == nil && at < c.Duration {
			runErr = clk.RunFor(c.Duration - at)
		}
		if runErr == nil && at != c.Duration {
			c.Sample(c.Duration, sess)
		}
	} else {
		runErr = clk.RunFor(c.Duration)
	}
	if err := sess.Close(); err != nil {
		return CallResult{}, err
	}
	if runErr != nil {
		return CallResult{}, runErr
	}
	res.ASRRequests = int(asr.calls.Load())
	res.Syntheses = int(syn.opened.Load())
	res.Published = int(tp.published.Load())
	return res, nil
}

// completeTurn scores every VAD stop as the end of the Turn.
type completeTurn struct{}

func (completeTurn) EndOfTurn([]int16) (float32, error) { return 0.8, nil }

// countingASR transcribes every segment as the same words.
type countingASR struct {
	latency time.Duration
	sleep   func(context.Context, time.Duration) error
	calls   atomic.Int64
}

func (a *countingASR) Transcribe(ctx context.Context, req transcribe.BatchRequest) (string, error) {
	a.calls.Add(1)
	if err := a.sleep(ctx, a.latency); err != nil {
		return "", err
	}
	if len(req.PCM) == 0 {
		return "", errors.New("replay: empty segment")
	}
	return "hello there", nil
}

// countingTTS counts the synthesis streams opened.
type countingTTS struct {
	tts    provider.Synthesizer
	opened atomic.Int64
}

func (t *countingTTS) Open(ctx context.Context, sink func(provider.Synthesis)) (provider.SynthesisStream, error) {
	t.opened.Add(1)
	return t.tts.Open(ctx, sink)
}

// loopTransport plays its cycle over and over in 20 ms frames, on one
// re-armed timer, and counts the frames published.
type loopTransport struct {
	clk       clock.Clock
	cycle     []int16
	published atomic.Int64
}

func (t *loopTransport) Start(ctx context.Context, onFrame func(audio.Frame)) error {
	frames := len(t.cycle) / audio.InFrameSamples
	if frames == 0 {
		return errors.New("replay: inbound cycle shorter than a frame")
	}
	i := 0
	var tm clock.Timer
	tick := func() {
		if ctx.Err() != nil {
			return
		}
		k := i % frames * audio.InFrameSamples
		onFrame(t.cycle[k : k+audio.InFrameSamples : k+audio.InFrameSamples])
		i++
		tm.Reset(audio.FrameDuration)
	}
	tm = t.clk.AfterFunc(audio.FrameDuration, tick)
	return nil
}

func (t *loopTransport) Publish(audio.Frame) error {
	t.published.Add(1)
	return nil
}
