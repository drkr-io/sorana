package tts

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"sync/atomic"

	"drkr.io/sorana/expression"
	"drkr.io/sorana/internal/inbox"
	"drkr.io/sorana/internal/provider/perr"
	"drkr.io/sorana/provider"
)

const providerOpenAI = "openai"

// OpenAIOptions configures an OpenAI-compatible speech adapter.
type OpenAIOptions struct {
	// BaseURL is the API root, such as "https://api.openai.com/v1".
	BaseURL string
	Model   string
	Voice   string
	// SampleRate is the rate of the PCM the server returns: 16000, 24000
	// or 48000 Hz. The API has no rate parameter, so it is declared here.
	SampleRate int
	// APIKey is sent as a bearer token; empty sends none.
	APIKey      string
	Expressions Mapping
	// Client defaults to http.DefaultClient. Timeouts belong to the
	// caller's context.
	Client *http.Client
}

// OpenAI synthesises through an OpenAI-compatible /audio/speech endpoint.
// Each Write is one request for raw PCM, asking for SSE streaming; the
// response's content type decides between base64 speech.audio.delta
// events and a raw PCM body. Requests run one at a time, in Write order.
type OpenAI struct {
	o OpenAIOptions
}

// NewOpenAI returns an OpenAI-compatible adapter.
func NewOpenAI(o OpenAIOptions) (*OpenAI, error) {
	if _, err := newPCMDecoder(o.SampleRate); err != nil {
		return nil, err
	}
	if o.Client == nil {
		o.Client = http.DefaultClient
	}
	o.BaseURL = strings.TrimSuffix(o.BaseURL, "/")
	return &OpenAI{o: o}, nil
}

// openAIJob is one request, or the end of the text when last is set.
type openAIJob struct {
	segment int
	input   string
	last    bool
}

// Open starts one Response's synthesis.
func (a *OpenAI) Open(ctx context.Context, sink func(provider.Synthesis)) (provider.SynthesisStream, error) {
	dec, err := newPCMDecoder(a.o.SampleRate)
	if err != nil {
		return nil, err
	}
	wctx, stop := context.WithCancel(ctx)
	s := &openAIStream{a: a, ctx: ctx, jobs: inbox.New[openAIJob](nil)}
	go s.jobs.Serve(wctx, func(j openAIJob) {
		if j.last {
			if ctx.Err() == nil {
				sink(provider.Synthesis{PCM: dec.flush(), Final: true, Segment: j.segment})
			}
			stop()
			return
		}
		if err := s.request(j, dec, sink); err != nil {
			s.failed.Store(true)
			if ctx.Err() == nil {
				sink(provider.Synthesis{Final: true, Err: err, Segment: j.segment})
			}
			stop()
		}
	})
	return s, nil
}

type openAIStream struct {
	a    *OpenAI
	ctx  context.Context
	jobs *inbox.Inbox[openAIJob]
	// segment counts Write calls; closed is set by Close. Both belong to
	// the writer.
	segment int
	closed  bool
	// failed is set by the worker once synthesis failed.
	failed atomic.Bool
	// audio is set by the worker once any audio was delivered.
	audio bool
}

// ErrClosed is returned by a Write after Close.
var ErrClosed = errors.New("tts: write after close")

// Write queues one request for text.
func (s *openAIStream) Write(t string, exprs []expression.Placement) (int, error) {
	if s.closed {
		return 0, ErrClosed
	}
	if err := s.ctx.Err(); err != nil {
		return 0, err
	}
	if s.failed.Load() {
		return 0, ErrFailed
	}
	input, dropped := render(t, exprs, s.a.o.Expressions)
	seg := s.segment
	s.segment++
	if strings.TrimSpace(input) != "" {
		s.jobs.Post(inbox.Normal, openAIJob{segment: seg, input: input})
	}
	return dropped, nil
}

// ErrFailed is returned by a Write after the stream delivered a failure.
var ErrFailed = errors.New("tts: synthesis failed")

// Close ends the text; a Final chunk follows the last request's audio.
func (s *openAIStream) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	s.jobs.Post(inbox.Normal, openAIJob{segment: max(s.segment-1, 0), last: true})
	return nil
}

type speechRequest struct {
	Model          string `json:"model"`
	Input          string `json:"input"`
	Voice          string `json:"voice"`
	ResponseFormat string `json:"response_format"`
	StreamFormat   string `json:"stream_format"`
}

// request runs one job and delivers its audio.
func (s *openAIStream) request(j openAIJob, dec *pcmDecoder, sink func(provider.Synthesis)) error {
	o := s.a.o
	body, err := json.Marshal(speechRequest{
		Model: o.Model, Input: j.input, Voice: o.Voice,
		ResponseFormat: "pcm", StreamFormat: "sse",
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(s.ctx, http.MethodPost, o.BaseURL+"/audio/speech", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream, audio/pcm")
	if o.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+o.APIKey)
	}
	resp, err := o.Client.Do(req)
	if err != nil {
		return s.transient(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		e := perr.StatusError(perr.TTS, providerOpenAI, resp)
		e.AfterAudio = s.audio
		return e
	}
	emit := func(pcm []int16) {
		if len(pcm) == 0 || s.ctx.Err() != nil {
			return
		}
		s.audio = true
		sink(provider.Synthesis{PCM: pcm, Segment: j.segment})
	}
	mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	switch mt {
	case "text/event-stream":
		return s.readSSE(resp.Body, dec, emit)
	case "", "audio/pcm", "audio/l16", "application/octet-stream":
		return s.readRaw(resp.Body, dec, emit)
	}
	return &perr.Error{Kind: perr.TTS, Provider: providerOpenAI, Class: perr.Protocol, Status: resp.StatusCode, Code: perr.CleanCode(strings.ReplaceAll(mt, "/", "."))}
}

func (s *openAIStream) transient(err error) error {
	if s.ctx.Err() != nil {
		return s.ctx.Err()
	}
	return &perr.Error{Kind: perr.TTS, Provider: providerOpenAI, Class: perr.Transient, AfterAudio: s.audio, Err: perr.StripURL(err)}
}

func (s *openAIStream) readRaw(r io.Reader, dec *pcmDecoder, emit func([]int16)) error {
	buf := make([]byte, 8<<10)
	for {
		n, err := r.Read(buf)
		emit(dec.decode(buf[:n]))
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return s.transient(err)
		}
	}
}

// sseEvent is the part of an OpenAI speech stream event Sorana reads.
type sseEvent struct {
	Type  string `json:"type"`
	Audio string `json:"audio"`
	Error struct {
		Code json.RawMessage `json:"code"`
		Type string          `json:"type"`
	} `json:"error"`
}

// maxSSELine bounds one SSE line: a base64 audio delta.
const maxSSELine = 4 << 20

// readSSE reads speech.audio.delta events until speech.audio.done,
// [DONE] or the end of the body.
func (s *openAIStream) readSSE(r io.Reader, dec *pcmDecoder, emit func([]int16)) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), maxSSELine)
	var data []byte
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) > 0 {
			if v, ok := bytes.CutPrefix(line, []byte("data:")); ok {
				if len(data) > 0 {
					data = append(data, '\n')
				}
				data = append(data, bytes.TrimPrefix(v, []byte(" "))...)
			}
			continue
		}
		done, err := s.sseEvent(data, dec, emit)
		data = data[:0]
		if done || err != nil {
			return err
		}
	}
	if err := sc.Err(); err != nil {
		return s.transient(err)
	}
	_, err := s.sseEvent(data, dec, emit)
	return err
}

// sseEvent handles one event's data and reports whether the stream is
// done.
func (s *openAIStream) sseEvent(data []byte, dec *pcmDecoder, emit func([]int16)) (bool, error) {
	if len(data) == 0 {
		return false, nil
	}
	if string(data) == "[DONE]" {
		return true, nil
	}
	var ev sseEvent
	if err := json.Unmarshal(data, &ev); err != nil {
		return true, &perr.Error{Kind: perr.TTS, Provider: providerOpenAI, Class: perr.Protocol, AfterAudio: s.audio, Err: errors.New("malformed SSE event")}
	}
	switch ev.Type {
	case "speech.audio.delta":
		pcm, err := base64.StdEncoding.DecodeString(ev.Audio)
		if err != nil {
			return true, &perr.Error{Kind: perr.TTS, Provider: providerOpenAI, Class: perr.Protocol, AfterAudio: s.audio, Err: errors.New("malformed base64 audio")}
		}
		emit(dec.decode(pcm))
	case "speech.audio.done":
		return true, nil
	case "error":
		var code string
		if json.Unmarshal(ev.Error.Code, &code) != nil || code == "" {
			code = ev.Error.Type
		}
		code = perr.CleanCode(code)
		class := perr.Classify(0, code)
		if class == perr.Protocol {
			class = perr.Transient // the server failed mid-stream
		}
		return true, &perr.Error{Kind: perr.TTS, Provider: providerOpenAI, Class: class, Code: code, AfterAudio: s.audio}
	}
	return false, nil
}
