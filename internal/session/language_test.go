package session_test

import (
	"context"
	"sync"
	"testing"
	"time"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/session"
	"drkr.io/sorana/internal/testsupport/fake"
	"drkr.io/sorana/internal/testsupport/vclock"
	"drkr.io/sorana/provider"
)

// hintTTS records the language hint each synthesis opens with.
type hintTTS struct {
	*fake.TTS
	mu    sync.Mutex
	langs []string
}

func (t *hintTTS) Open(ctx context.Context, sink func(provider.Synthesis)) (provider.SynthesisStream, error) {
	t.mu.Lock()
	t.langs = append(t.langs, provider.LanguageHintOf(ctx).Get())
	t.mu.Unlock()
	return t.TTS.Open(ctx, sink)
}

// hintASR keeps the language hint its stream opened with.
type hintASR struct {
	*fake.ASR
	hint *provider.LanguageHint
}

func (a *hintASR) Open(ctx context.Context, sink func(provider.Transcript)) (provider.TranscribeStream, error) {
	a.hint = provider.LanguageHintOf(ctx)
	return a.ASR.Open(ctx, sink)
}

// The Session's language from call.accept, call.dial or Attach reaches
// the ASR and TTS as a hint, and session.set_language changes it; a
// Session on the configured default gives no hint, so providers detect.
func TestLanguageHint(t *testing.T) {
	for _, tc := range []struct{ start, want string }{{"sk-SK", "sk-SK"}, {"", ""}} {
		tr := vclock.NewTracker()
		clk := vclock.New(tr)
		tts := &hintTTS{TTS: &fake.TTS{Clock: clk, FramesPerRune: 1, ChunkFrames: 25, ChunkEvery: 100 * time.Millisecond}}
		asr := &hintASR{ASR: &fake.ASR{Clock: clk}}
		sess, err := session.Start(context.Background(), session.Config{
			ID: "s1", Clock: clk, Language: tc.start,
			Transport: fake.NewTransport(clk, nil),
			VAD:       fake.VAD{Threshold: 500},
			ASR:       asr,
			TTS:       tts,
			Agent:     func(*soranav1.EngineMessage) {},
			Counter:   tr,
		})
		if err != nil {
			t.Fatal(err)
		}
		say := func(id string) {
			sess.Send(start(id))
			for _, m := range delta(id, "hi", true) {
				sess.Send(m)
			}
			if err := clk.RunFor(time.Second); err != nil {
				t.Fatal(err)
			}
		}
		say("a")
		if got := asr.hint.Get(); got != tc.want {
			t.Errorf("start %q: ASR hint %q, want %q", tc.start, got, tc.want)
		}
		sess.Send(&soranav1.AgentMessage{SessionId: "s1", Payload: &soranav1.AgentMessage_SessionSetLanguage{
			SessionSetLanguage: &soranav1.SessionSetLanguage{Language: "de"},
		}})
		say("b")
		tts.mu.Lock()
		langs := tts.langs
		tts.mu.Unlock()
		if len(langs) != 2 || langs[0] != tc.want || langs[1] != "de" {
			t.Errorf("start %q: TTS hints %q, want [%q de]", tc.start, langs, tc.want)
		}
		if got := asr.hint.Get(); got != "de" {
			t.Errorf("start %q: ASR hint after set_language %q, want de", tc.start, got)
		}
		_ = sess.Close()
	}
}
