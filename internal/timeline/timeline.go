// Package timeline records opt-in Session timelines: the controller's
// inputs (voice activity, turn-detector scores, ASR and TTS results, Agent
// messages, network stats, participants and notices) and its outputs
// (engine-to-Agent messages and decision lines), one JSON object per line.
//
// A timeline holds no conversation text and no audio. Text is replaced by
// its Shape: code-point length and word count. Inbound audio appears only
// as the VAD's speech/silence transitions, synthesised audio only as chunk
// sizes. Credentials never enter it: the Session sees none, and proto
// fields marked debug_redact are cleared like text.
//
// The inputs are those of the Seam A replay harness
// (internal/testsupport/replay): its FromTimeline turns a timeline back
// into a replay Scenario, so a field recording replays deterministically
// with every text replaced by a placeholder of the same Shape.
package timeline

import (
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"drkr.io/sorana/internal/provider/perr"
)

// Version is the timeline format version, in the header line.
const Version = 1

// Header is a timeline's first line.
type Header struct {
	V           int       `json:"v"`
	Session     string    `json:"session"`
	Participant string    `json:"participant,omitempty"`
	Language    string    `json:"language,omitempty"`
	Start       time.Time `json:"start"`
}

// Kind names an Event.
type Kind string

// Event kinds. Inputs first, then outputs and markers.
const (
	// KindVAD: the VAD's verdict on inbound audio changed to Speech.
	KindVAD Kind = "vad"
	// KindFrames: At is when the last inbound frame was scored.
	KindFrames Kind = "frames"
	// KindTurn: the Session has a turn detector.
	KindTurn Kind = "turn"
	// KindScore: the turn detector scored a VAD stop.
	KindScore Kind = "score"
	// KindASR: the ASR is opened; Partials says whether it sends partials.
	KindASR Kind = "asr"
	// KindTranscript: an ASR result.
	KindTranscript Kind = "transcript"
	// KindTTSOpen: the TTS opened Stream (Err: it failed to).
	KindTTSOpen Kind = "tts_open"
	// KindTTSWrite: the controller wrote text to Stream; Dropped is the
	// TTS's dropped-Expression count.
	KindTTSWrite Kind = "tts_write"
	// KindTTSClose: the controller closed Stream.
	KindTTSClose Kind = "tts_close"
	// KindSynthesis: a chunk of Stream's audio.
	KindSynthesis Kind = "synthesis"
	// KindRTT: the transport's round-trip time, when the Session read a
	// new value.
	KindRTT Kind = "rtt"
	// KindAgent: an Agent message reached the Session.
	KindAgent Kind = "agent"
	// KindParticipant: a remote participant identity joined or Left.
	KindParticipant Kind = "participant"
	// KindNotice: the engine asked the Session to play a local notice.
	KindNotice Kind = "notice"
	// KindCallEnded: the call ended outside Sorana (Session.End) with
	// Reason.
	KindCallEnded Kind = "call_ended"
	// KindShutdown: the daemon shut the Session down (Session.Shutdown).
	KindShutdown Kind = "shutdown"
	// KindConnection: the Agent's connection changed; Connection is one
	// of the Connection values.
	KindConnection Kind = "connection"
	// KindMeter: the reliability policy recorded a provider request for
	// usage accounting.
	KindMeter Kind = "meter"
	// KindDraftsSpent: a per-day Draft cap was spent when the controller
	// was about to offer a Draft.
	KindDraftsSpent Kind = "drafts_spent"
	// KindEmit: an engine-to-Agent message (output).
	KindEmit Kind = "emit"
	// KindTrace: a controller decision line (output).
	KindTrace Kind = "trace"
	// KindTruncated: the size cap was reached; nothing follows.
	KindTruncated Kind = "truncated"
	// KindEnd: the Session ended.
	KindEnd Kind = "end"
)

// Event is one timeline line after the header. Fields not used by its Kind
// are empty.
type Event struct {
	// At is the time since the Session started.
	At   time.Duration `json:"at"`
	Kind Kind          `json:"k"`

	Speech bool    `json:"speech,omitempty"`
	Score  float32 `json:"score,omitempty"`
	// Err reports a failed provider call.
	Err      *Failure `json:"err,omitempty"`
	Partials bool     `json:"partials,omitempty"`

	// Transcript.
	Segment  int    `json:"segment,omitempty"`
	Partial  bool   `json:"partial,omitempty"`
	Endpoint bool   `json:"endpoint,omitempty"`
	Language string `json:"language,omitempty"`
	// Text is the Shape of a transcript or of text written to the TTS.
	Text *Shape `json:"text,omitempty"`

	// TTS.
	Stream  int    `json:"stream,omitempty"`
	Dropped int    `json:"dropped,omitempty"`
	Samples int    `json:"samples,omitempty"`
	Final   bool   `json:"final,omitempty"`
	Marks   []Mark `json:"marks,omitempty"`

	RTT time.Duration `json:"rtt,omitempty"`

	Identity string `json:"identity,omitempty"`
	Left     bool   `json:"left,omitempty"`
	Notice   string `json:"notice,omitempty"`
	// Reason is a sorana.v1 SessionStateReason name.
	Reason     string     `json:"reason,omitempty"`
	Connection Connection `json:"connection,omitempty"`

	// Meter: the request's provider, the audio (ASR) or code points (TTS)
	// sent, and whether they were a retry or partly sent before. Audio is
	// also a transcript's audio sent.
	ProviderKind perr.Kind     `json:"provider_kind,omitempty"`
	Provider     string        `json:"provider,omitempty"`
	Audio        time.Duration `json:"audio,omitempty"`
	Chars        int           `json:"chars,omitempty"`
	Retry        bool          `json:"retry,omitempty"`
	Duplicate    time.Duration `json:"duplicate,omitempty"`

	// Msg is a redacted AgentMessage or EngineMessage in protojson;
	// Shapes are its redacted fields' Shapes, in Redact order.
	Msg    json.RawMessage `json:"msg,omitempty"`
	Shapes []Shape         `json:"shapes,omitempty"`

	Line string `json:"line,omitempty"`
}

// Connection is a change of the Agent's connection.
type Connection string

// Connection changes.
const (
	ConnectionLost    Connection = "lost"
	ConnectionResumed Connection = "resumed"
	ConnectionGone    Connection = "gone"
)

// Failure is what a timeline keeps of a provider error: its
// classification, never its message.
type Failure struct {
	Kind       perr.Kind  `json:"kind,omitempty"`
	Provider   string     `json:"provider,omitempty"`
	Class      perr.Class `json:"class,omitempty"`
	Status     int        `json:"status,omitempty"`
	Code       string     `json:"code,omitempty"`
	AfterAudio bool       `json:"after_audio,omitempty"`
}

// FailureOf returns err's Failure, or nil for no error.
func FailureOf(err error) *Failure {
	if err == nil {
		return nil
	}
	var e *perr.Error
	if !errors.As(err, &e) {
		return &Failure{}
	}
	return &Failure{
		Kind: e.Kind, Provider: e.Provider, Class: e.Class, Status: e.Status,
		Code: perr.CleanCode(e.Code), AfterAudio: e.AfterAudio,
	}
}

// Err rebuilds an error of the same classification: a *perr.Error,
// or an unclassified error for a Failure without a class.
func (f *Failure) Err() error {
	if f == nil {
		return nil
	}
	if *f == (Failure{}) {
		return errUnclassified
	}
	return &perr.Error{
		Kind: f.Kind, Provider: f.Provider, Class: f.Class, Status: f.Status,
		Code: f.Code, AfterAudio: f.AfterAudio,
	}
}

var errUnclassified = errors.New("timeline: recorded provider error")

// Mark is a provider.WordMark: offsets, no text.
type Mark struct {
	End    int `json:"end"`
	Sample int `json:"sample"`
}

// Shape is what a timeline keeps of a text: its length in code points and
// its whitespace-separated word count.
type Shape struct {
	Len   int `json:"len"`
	Words int `json:"words"`
}

// ShapeOf returns s's Shape.
func ShapeOf(s string) Shape {
	return Shape{Len: utf8.RuneCountInString(s), Words: len(strings.Fields(s))}
}

// Placeholder returns a text of Shape sh: its words are runs of "x" as
// even in length as the Shape allows, separated by single spaces.
func Placeholder(sh Shape) string {
	if sh.Words <= 0 || sh.Len < 2*sh.Words-1 {
		return strings.Repeat(" ", max(sh.Len, 0))
	}
	letters := sh.Len - (sh.Words - 1)
	var b strings.Builder
	b.Grow(sh.Len)
	for i := range sh.Words {
		if i > 0 {
			b.WriteByte(' ')
		}
		n := letters / sh.Words
		if i < letters%sh.Words {
			n++
		}
		b.WriteString(strings.Repeat("x", n))
	}
	return b.String()
}
