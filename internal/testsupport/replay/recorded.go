package replay

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/audio"
	"drkr.io/sorana/expression"
	"drkr.io/sorana/internal/core"
	"drkr.io/sorana/internal/provider/policy"
	"drkr.io/sorana/internal/testsupport/fake"
	"drkr.io/sorana/internal/testsupport/vclock"
	"drkr.io/sorana/internal/timeline"
	"drkr.io/sorana/internal/usage"
	"drkr.io/sorana/provider"
)

// FromTimeline turns a recorded timeline into a Scenario that replays it.
// The VAD transitions become an inbound fixture, the Agent messages a
// Script (with no echo Agent), and the network stats, participants and
// notices their steps; the turn detector, ASR and TTS replay their
// recorded results at their recorded times. Every text is a placeholder
// of its recorded Shape and synthesised audio is a tone of the recorded
// length, so the event log matches the recorded Session's except in text
// and audio hashes.
//
// Settings are not recorded: set TurnTaking, Scheduling, Reactions,
// Prosody, Usage and Speculation to the recorded Session's. Whether the
// Agent took Drafts comes from the recorded session.started, and each
// time a per-day Draft cap was spent is replayed. A truncated timeline is
// an error.
func FromTimeline(tl *timeline.Timeline) (Scenario, error) {
	if tl.Truncated {
		return Scenario{}, errors.New("replay: timeline is truncated")
	}
	s := Scenario{Language: tl.Header.Language, Recorded: tl, NoEcho: true, NoTurnDetector: true}
	var voiced []bool
	speech := false
	// fill extends voiced with speech up to and including the frame
	// scored at at; the first frame arrives one frame after the start.
	fill := func(at time.Duration) int {
		i := int((at+audio.FrameDuration/2)/audio.FrameDuration) - 1
		for len(voiced) < i {
			voiced = append(voiced, speech)
		}
		return i
	}
	for _, e := range tl.Events {
		switch e.Kind {
		case timeline.KindVAD:
			fill(e.At)
			speech = e.Speech
		case timeline.KindFrames:
			if i := fill(e.At); len(voiced) == i {
				voiced = append(voiced, speech)
			}
		case timeline.KindTurn:
			s.NoTurnDetector = false
		case timeline.KindAgent:
			m := &soranav1.AgentMessage{}
			if err := protojson.Unmarshal(e.Msg, m); err != nil {
				return Scenario{}, fmt.Errorf("replay: agent message at %v: %w", e.At, err)
			}
			timeline.Restore(m, e.Shapes)
			s.Script = append(s.Script, Step{At: e.At, Msg: m})
		case timeline.KindRTT:
			s.Network = append(s.Network, NetworkStep{At: e.At, RTT: e.RTT})
		case timeline.KindParticipant:
			s.Participants = append(s.Participants, ParticipantStep{At: e.At, Identity: e.Identity, Left: e.Left})
		case timeline.KindNotice:
			s.Notices = append(s.Notices, NoticeStep{At: e.At, Kind: e.Notice})
		case timeline.KindCallEnded:
			r, ok := soranav1.SessionStateReason_value[e.Reason]
			if !ok {
				return Scenario{}, fmt.Errorf("replay: unknown end reason %q at %v", e.Reason, e.At)
			}
			if s.End == nil {
				s.End = &EndStep{At: e.At, Reason: soranav1.SessionStateReason(r)}
			}
		case timeline.KindShutdown:
			if s.Shutdown == nil {
				s.Shutdown = &ShutdownStep{At: e.At}
			}
		case timeline.KindConnection:
			s.Connection = append(s.Connection, ConnectionStep{At: e.At, Event: e.Connection})
		case timeline.KindDraftsSpent:
			s.DraftsSpent = append(s.DraftsSpent, e.At)
		case timeline.KindEmit:
			if e.At == 0 && !s.Drafts {
				// session.started, the first message, says whether the
				// Session offered Drafts.
				m := &soranav1.EngineMessage{}
				if err := protojson.Unmarshal(e.Msg, m); err != nil {
					return Scenario{}, fmt.Errorf("replay: engine message at %v: %w", e.At, err)
				}
				s.Drafts = m.GetSessionStarted().GetCapabilities().GetSpeculation()
			}
		}
		s.Duration = e.At
	}
	var in fake.Fixture
	for i := 0; i < len(voiced); {
		j := i
		for j < len(voiced) && voiced[j] == voiced[i] {
			j++
		}
		d := time.Duration(j-i) * audio.FrameDuration
		if voiced[i] {
			in.Speech(d)
		} else {
			in.Silence(d)
		}
		i = j
	}
	s.Inbound = in.PCM()
	return s, nil
}

// recordedUsage accounts usage on a Ledger with s.Usage and records on it
// the provider requests the timeline's reliability policy metered, at
// their recorded times. The recorded ASR and TTS results already carry
// the policy's decisions, budget exhaustion included. The caller closes
// the Ledger.
func recordedUsage(cfg *core.Config, s Scenario, clk *vclock.Clock, _ *vclock.Tracker) (*usage.Ledger, error) {
	o := *s.Usage
	o.Clock = clk
	ledger, err := usage.New(o)
	if err != nil {
		return nil, err
	}
	for _, e := range s.Recorded.Events {
		if e.Kind != timeline.KindMeter {
			continue
		}
		ev := policy.Event{
			Kind: e.ProviderKind, Provider: e.Provider, Audio: e.Audio, Chars: e.Chars,
			Retry: e.Retry, Duplicate: e.Duplicate, Err: e.Err.Err(),
		}
		clk.AfterFunc(e.At-clk.Now().Sub(vclock.Epoch), func() { ledger.Record("s1", ev) })
	}
	cfg.Usage = ledger
	return ledger, nil
}

// recordedProviders returns the turn detector (nil for none), ASR and TTS
// that replay tl's results on clk.
func recordedProviders(tl *timeline.Timeline, clk *vclock.Clock) (provider.TurnDetector, provider.Transcriber, provider.Synthesizer) {
	var turn *recordedTurn
	asr := &recordedASR{clk: clk}
	tts := &recordedTTS{clk: clk}
	stream := func(n int) *recordedSynthesis {
		for len(tts.streams) <= n {
			tts.streams = append(tts.streams, &recordedSynthesis{})
		}
		return tts.streams[n]
	}
	for _, e := range tl.Events {
		switch e.Kind {
		case timeline.KindTurn:
			turn = &recordedTurn{}
		case timeline.KindScore:
			if turn != nil {
				turn.scores = append(turn.scores, e)
			}
		case timeline.KindASR:
			asr.partials = e.Partials
		case timeline.KindTranscript:
			asr.results = append(asr.results, e)
		case timeline.KindTTSOpen:
			stream(e.Stream).openErr = e.Err
		case timeline.KindTTSWrite:
			st := stream(e.Stream)
			st.writes = append(st.writes, e)
		case timeline.KindTTSClose:
			stream(e.Stream).closeErr = e.Err
		case timeline.KindSynthesis:
			st := stream(e.Stream)
			st.chunks = append(st.chunks, e)
		}
	}
	if turn == nil {
		return nil, asr, tts
	}
	return turn, asr, tts
}

// recordedTurn returns the recorded scores in call order; it is called
// from one listener goroutine.
type recordedTurn struct {
	scores []timeline.Event
	n      int
}

func (d *recordedTurn) EndOfTurn([]int16) (float32, error) {
	if d.n >= len(d.scores) {
		return 0, errors.New("replay: no recorded score left")
	}
	e := d.scores[d.n]
	d.n++
	if e.Err != nil {
		return 0, e.Err.Err()
	}
	return e.Score, nil
}

// recordedASR delivers the recorded transcripts at their recorded times,
// whatever audio it is given.
type recordedASR struct {
	clk      *vclock.Clock
	partials bool
	results  []timeline.Event
}

func (a *recordedASR) Partials() bool { return a.partials }

func (a *recordedASR) Open(_ context.Context, sink func(provider.Transcript)) (provider.TranscribeStream, error) {
	for _, e := range a.results {
		t := provider.Transcript{
			Segment: e.Segment, Partial: e.Partial, Endpoint: e.Endpoint, Language: e.Language,
			Err: e.Err.Err(), Audio: e.Audio,
		}
		if e.Text != nil {
			t.Text = timeline.Placeholder(*e.Text)
		}
		a.clk.AfterFunc(a.delay(e.At), func() { sink(t) })
	}
	return recordedTranscribeStream{}, nil
}

func (a *recordedASR) delay(at time.Duration) time.Duration {
	return at - a.clk.Now().Sub(vclock.Epoch)
}

type recordedTranscribeStream struct{}

func (recordedTranscribeStream) Write(audio.Frame) error { return nil }
func (recordedTranscribeStream) Commit(int) error        { return nil }
func (recordedTranscribeStream) Close() error            { return nil }

// recordedTTS replays the nth recorded synthesis on its nth Open.
type recordedTTS struct {
	clk     *vclock.Clock
	mu      sync.Mutex
	streams []*recordedSynthesis
	opened  int
}

type recordedSynthesis struct {
	openErr, closeErr *timeline.Failure
	writes            []timeline.Event
	chunks            []timeline.Event
	written           int
}

func (t *recordedTTS) Open(_ context.Context, sink func(provider.Synthesis)) (provider.SynthesisStream, error) {
	t.mu.Lock()
	n := t.opened
	t.opened++
	t.mu.Unlock()
	if n >= len(t.streams) {
		return nil, errors.New("replay: no recorded synthesis left")
	}
	st := t.streams[n]
	if st.openErr != nil {
		return nil, st.openErr.Err()
	}
	for _, e := range st.chunks {
		at := e.At - t.clk.Now().Sub(vclock.Epoch)
		t.clk.AfterFunc(at, func() {
			s := provider.Synthesis{PCM: tone(e.Samples), Final: e.Final, Segment: e.Segment, Err: e.Err.Err()}
			for _, m := range e.Marks {
				s.Words = append(s.Words, provider.WordMark{End: m.End, Sample: m.Sample})
			}
			sink(s)
		})
	}
	return st, nil
}

// Write returns the recorded result of the matching Write.
func (s *recordedSynthesis) Write(string, []expression.Placement) (int, error) {
	if s.written >= len(s.writes) {
		return 0, nil
	}
	e := s.writes[s.written]
	s.written++
	return e.Dropped, e.Err.Err()
}

func (s *recordedSynthesis) Close() error { return s.closeErr.Err() }

// tone returns n samples of a 440 Hz sine at audio.OutRate, standing in
// for audio the timeline does not record.
func tone(n int) []int16 {
	pcm := make([]int16, n)
	for i := range pcm {
		pcm[i] = int16(8000 * math.Sin(2*math.Pi*440*float64(i)/audio.OutRate))
	}
	return pcm
}
