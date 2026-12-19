package engine_test

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/audio"
	"drkr.io/sorana/engine"
	"drkr.io/sorana/expression"
	"drkr.io/sorana/provider"
)

// loudVAD treats a frame as speech when any sample is loud.
type loudVAD struct{}

func (loudVAD) Speech(f audio.Frame) float32 {
	for _, s := range f {
		if s > 1000 || s < -1000 {
			return 1
		}
	}
	return 0
}

// echoASR "recognises" the same words for every segment.
type echoASR struct{ words string }

func (a echoASR) Open(_ context.Context, sink func(provider.Transcript)) (provider.TranscribeStream, error) {
	return &asrStream{sink: sink, words: a.words}, nil
}

type asrStream struct {
	sink  func(provider.Transcript)
	words string
}

func (*asrStream) Write(audio.Frame) error { return nil }
func (*asrStream) Close() error            { return nil }
func (s *asrStream) Commit(segment int) error {
	s.sink(provider.Transcript{Segment: segment, Text: s.words, Endpoint: true})
	return nil
}

// toneTTS answers each Response with 200 ms of audio.
type toneTTS struct{}

func (toneTTS) Open(_ context.Context, sink func(provider.Synthesis)) (provider.SynthesisStream, error) {
	return &ttsStream{sink: sink}, nil
}

type ttsStream struct{ sink func(provider.Synthesis) }

func (*ttsStream) Write(string, []expression.Placement) (int, error) { return 0, nil }
func (s *ttsStream) Close() error {
	go func() {
		s.sink(provider.Synthesis{PCM: make([]int16, 10*audio.OutFrameSamples)})
		s.sink(provider.Synthesis{Final: true})
	}()
	return nil
}

// callTransport plays one user utterance, then silence, in real time and
// counts the frames the engine publishes back.
type callTransport struct{ published atomic.Int64 }

func (t *callTransport) Start(ctx context.Context, onFrame func(audio.Frame)) error {
	go func() {
		tick := time.NewTicker(audio.FrameDuration)
		defer tick.Stop()
		for i := 0; ctx.Err() == nil; i++ {
			frame := make(audio.Frame, audio.InFrameSamples)
			if i < 25 { // half a second of speech
				for j := range frame {
					frame[j] = 8000 * int16(1-2*(j/40%2))
				}
			}
			onFrame(frame)
			<-tick.C
		}
	}()
	return nil
}

func (t *callTransport) Publish(audio.Frame) error { t.published.Add(1); return nil }

// An embedder runs the engine in process with its own providers and
// transport, and plays the Agent itself through the generated types.
func Example() {
	eng, err := engine.New(engine.Config{
		VAD: loudVAD{},
		ASR: echoASR{words: "hello there"},
		TTS: toneTTS{},
	})
	if err != nil {
		panic(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	tr := &callTransport{}
	messages := make(chan *soranav1.EngineMessage, 64)
	sess, err := eng.NewSession(ctx, engine.SessionConfig{
		ID:          "call-1",
		Participant: "alice",
		Transport:   tr,
		// The callback must not block: queue for the Agent's own loop.
		Agent: func(m *soranav1.EngineMessage) { messages <- m },
	})
	if err != nil {
		panic(err)
	}

	var once sync.Once
	for m := range messages {
		if m.GetSessionStarted() != nil {
			fmt.Println("session started")
		}
		tt := m.GetTurnTranscript()
		if tt == nil || !tt.GetCommitted() {
			continue
		}
		once.Do(func() {
			fmt.Printf("user said: %q\n", tt.GetText())
			send := func(p *soranav1.AgentMessage) { p.SessionId = "call-1"; sess.Send(p) }
			send(&soranav1.AgentMessage{Payload: &soranav1.AgentMessage_ResponseStart{
				ResponseStart: &soranav1.ResponseStart{ResponseId: "r1", TurnId: tt.GetTurnId()}}})
			send(&soranav1.AgentMessage{Payload: &soranav1.AgentMessage_ResponseDelta{
				ResponseDelta: &soranav1.ResponseDelta{ResponseId: "r1", Text: "Hi, how can I help?"}}})
			send(&soranav1.AgentMessage{Payload: &soranav1.AgentMessage_ResponseDone{
				ResponseDone: &soranav1.ResponseDone{ResponseId: "r1"}}})
		})
		break
	}
	go func() {
		for range messages { // keep the callback unblocked
		}
	}()
	for tr.published.Load() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	fmt.Println("assistant audio published")
	if err := sess.Close(); err != nil {
		panic(err)
	}

	// Output:
	// session started
	// user said: "hello there"
	// assistant audio published
}
