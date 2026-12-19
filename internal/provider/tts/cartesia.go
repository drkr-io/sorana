package tts

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"drkr.io/sorana/expression"
	"drkr.io/sorana/internal/clock"
	"drkr.io/sorana/internal/provider/langtag"
	"drkr.io/sorana/internal/provider/perr"
	"drkr.io/sorana/provider"
)

const providerCartesia = "cartesia"

// CartesiaVersion is the API version the adapter speaks.
const CartesiaVersion = "2025-04-16"

// DefaultIdleTimeout is how long a Cartesia connection stays open with no
// Response synthesising.
const DefaultIdleTimeout = time.Minute

// maxMessage bounds one WebSocket message: a base64 audio chunk.
const maxMessage = 4 << 20

// CartesiaOptions configures a Cartesia-style WebSocket adapter.
type CartesiaOptions struct {
	// URL is the WebSocket endpoint, such as
	// "wss://api.cartesia.ai/tts/websocket".
	URL   string
	Model string
	Voice string
	// SampleRate is the requested PCM rate: 16000, 24000 or 48000 Hz.
	SampleRate int
	// APIKey is sent in the X-API-Key header; empty sends none.
	APIKey      string
	Expressions Mapping
	// Clock times the idle close; clock.Real() when nil.
	Clock clock.Clock
	// IdleTimeout defaults to DefaultIdleTimeout.
	IdleTimeout time.Duration
	// Client dials the WebSocket; nil uses http.DefaultClient.
	Client *http.Client
}

// Cartesia synthesises over one shared WebSocket, multiplexing each
// Response as a context ID: text streams in as it is written and PCM
// streams back. The connection is dialled on demand and closed once idle.
type Cartesia struct {
	o CartesiaOptions

	mu   sync.Mutex
	conn *cartesiaConn
}

// NewCartesia returns a Cartesia-style adapter.
func NewCartesia(o CartesiaOptions) (*Cartesia, error) {
	if _, err := newPCMDecoder(o.SampleRate); err != nil {
		return nil, err
	}
	if o.Clock == nil {
		o.Clock = clock.Real()
	}
	if o.IdleTimeout <= 0 {
		o.IdleTimeout = DefaultIdleTimeout
	}
	return &Cartesia{o: o}, nil
}

// Close closes the connection, failing any Response still synthesising.
func (a *Cartesia) Close() error {
	a.mu.Lock()
	c := a.conn
	a.conn = nil
	a.mu.Unlock()
	if c == nil {
		return nil
	}
	c.close()
	<-c.done
	return nil
}

// cartesiaConn is one WebSocket and the Responses multiplexed on it.
type cartesiaConn struct {
	a    *Cartesia
	ws   *websocket.Conn
	stop context.CancelFunc
	done chan struct{} // closed when the reader exits

	mu      sync.Mutex
	streams map[string]*cartesiaStream
	idle    clock.Timer
	closed  bool
}

// dial returns the live connection, dialling one if needed.
func (a *Cartesia) dial(ctx context.Context) (*cartesiaConn, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.conn != nil {
		return a.conn, nil
	}
	h := http.Header{}
	h.Set("Cartesia-Version", CartesiaVersion)
	if a.o.APIKey != "" {
		h.Set("X-API-Key", a.o.APIKey)
	}
	ws, resp, err := websocket.Dial(ctx, a.o.URL, &websocket.DialOptions{HTTPClient: a.o.Client, HTTPHeader: h})
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if resp != nil && resp.StatusCode != http.StatusSwitchingProtocols {
			if resp.Body != nil {
				defer func() { _ = resp.Body.Close() }()
			}
			return nil, perr.StatusError(perr.TTS, providerCartesia, resp)
		}
		return nil, &perr.Error{Kind: perr.TTS, Provider: providerCartesia, Class: perr.Transient, Err: perr.StripURL(err)}
	}
	ws.SetReadLimit(maxMessage)
	cctx, stop := context.WithCancel(context.Background())
	c := &cartesiaConn{a: a, ws: ws, stop: stop, done: make(chan struct{}), streams: map[string]*cartesiaStream{}}
	a.conn = c
	go c.read(cctx)
	return c, nil
}

// close shuts the connection; the reader fails any remaining stream.
func (c *cartesiaConn) close() {
	c.mu.Lock()
	c.closed = true
	if c.idle != nil {
		c.idle.Stop()
	}
	c.mu.Unlock()
	c.stop()
	_ = c.ws.CloseNow()
}

// detach forgets the connection once it is dead, so the next Open dials.
func (a *Cartesia) detach(c *cartesiaConn) {
	a.mu.Lock()
	if a.conn == c {
		a.conn = nil
	}
	a.mu.Unlock()
}

// register adds s, or reports false when the connection is closing.
func (c *cartesiaConn) register(s *cartesiaStream) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return false
	}
	if c.idle != nil {
		c.idle.Stop()
		c.idle = nil
	}
	c.streams[s.id] = s
	return true
}

// remove drops s and arms the idle close when it was the last stream.
func (c *cartesiaConn) remove(s *cartesiaStream) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.streams[s.id] != s {
		return
	}
	delete(c.streams, s.id)
	if len(c.streams) > 0 || c.closed {
		return
	}
	var t clock.Timer
	t = c.a.o.Clock.AfterFunc(c.a.o.IdleTimeout, func() {
		c.mu.Lock()
		idle := c.idle == t && len(c.streams) == 0 && !c.closed
		c.mu.Unlock()
		if idle {
			c.a.detach(c)
			c.close()
		}
	})
	c.idle = t
}

type cartesiaResponse struct {
	Type       string `json:"type"`
	ContextID  string `json:"context_id"`
	Data       string `json:"data"`
	Done       bool   `json:"done"`
	FlushID    int    `json:"flush_id"`
	StatusCode int    `json:"status_code"`
	ErrorCode  string `json:"error_code"`
}

// read dispatches messages to their streams until the connection fails
// or closes, then fails the streams left.
func (c *cartesiaConn) read(ctx context.Context) {
	defer close(c.done)
	var err error
	for {
		var b []byte
		_, b, err = c.ws.Read(ctx)
		if err != nil {
			// A close reason is provider free text: keep only its status.
			var ce websocket.CloseError
			if errors.As(err, &ce) {
				err = fmt.Errorf("closed with status %d", ce.Code)
			}
			break
		}
		var m cartesiaResponse
		if json.Unmarshal(b, &m) != nil {
			err = errors.New("malformed message")
			break
		}
		c.mu.Lock()
		s := c.streams[m.ContextID]
		c.mu.Unlock()
		if s != nil {
			s.handle(m)
		}
	}
	c.a.detach(c)
	c.mu.Lock()
	c.closed = true
	streams := make([]*cartesiaStream, 0, len(c.streams))
	for _, s := range c.streams {
		streams = append(streams, s)
	}
	clear(c.streams)
	c.mu.Unlock()
	c.stop()
	_ = c.ws.CloseNow()
	for _, s := range streams {
		s.fail(&perr.Error{Kind: perr.TTS, Provider: providerCartesia, Class: perr.Transient, AfterAudio: s.hadAudio(), Err: err})
	}
}

// Open starts one Response's synthesis under a new context ID.
func (a *Cartesia) Open(ctx context.Context, sink func(provider.Synthesis)) (provider.SynthesisStream, error) {
	dec, err := newPCMDecoder(a.o.SampleRate)
	if err != nil {
		return nil, err
	}
	var id [16]byte
	_, _ = rand.Read(id[:])
	s := &cartesiaStream{a: a, ctx: ctx, sink: sink, dec: dec, id: hex.EncodeToString(id[:]),
		lang: langtag.Primary(provider.LanguageHintOf(ctx).Get())}
	for {
		c, err := a.dial(ctx)
		if err != nil {
			return nil, err
		}
		s.conn = c
		if c.register(s) {
			break
		}
		// The connection closed between dial and register.
		a.detach(c)
	}
	s.mu.Lock()
	s.unwatch = context.AfterFunc(ctx, s.cancel)
	s.mu.Unlock()
	return s, nil
}

// cartesiaStream is one Response's context on the connection.
type cartesiaStream struct {
	a    *Cartesia
	conn *cartesiaConn
	ctx  context.Context
	sink func(provider.Synthesis)
	dec  *pcmDecoder // reader only
	id   string
	// lang is the Session's language at Open; "" lets the model choose.
	lang string

	// writes counts Write calls; closed is set by Close. Writer only.
	writes int
	closed bool

	mu sync.Mutex
	// flushed[k] is the Write index of the k-th transcript sent; the
	// server numbers flushes from 1.
	flushed []int
	// last is the last Write index, set by Close.
	last    int
	ended   bool
	audio   bool
	unwatch func() bool
}

type cartesiaVoice struct {
	Mode string `json:"mode"`
	ID   string `json:"id"`
}

type cartesiaFormat struct {
	Container  string `json:"container"`
	Encoding   string `json:"encoding"`
	SampleRate int    `json:"sample_rate"`
}

type cartesiaRequest struct {
	ModelID      string         `json:"model_id"`
	Transcript   string         `json:"transcript"`
	Voice        cartesiaVoice  `json:"voice"`
	OutputFormat cartesiaFormat `json:"output_format"`
	ContextID    string         `json:"context_id"`
	Language     string         `json:"language,omitempty"`
	Continue     bool           `json:"continue"`
	Flush        bool           `json:"flush,omitempty"`
}

type cartesiaCancel struct {
	ContextID string `json:"context_id"`
	Cancel    bool   `json:"cancel"`
}

// Write sends text to the context, continuing it.
func (s *cartesiaStream) Write(t string, exprs []expression.Placement) (int, error) {
	if s.closed {
		return 0, ErrClosed
	}
	if err := s.ctx.Err(); err != nil {
		return 0, err
	}
	input, dropped := render(t, exprs, s.a.o.Expressions)
	seg := s.writes
	s.writes++
	if strings.TrimSpace(input) == "" {
		return dropped, nil
	}
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return dropped, ErrFailed
	}
	s.flushed = append(s.flushed, seg)
	s.mu.Unlock()
	return dropped, s.send(input, true)
}

// Close ends the context's text; the server finishes it with done.
func (s *cartesiaStream) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	s.mu.Lock()
	sent, ended := len(s.flushed) > 0, s.ended
	s.last = max(s.writes-1, 0)
	s.mu.Unlock()
	if ended {
		return nil // already failed or cancelled
	}
	if !sent {
		// Nothing to speak: the server never saw this context.
		s.finish(provider.Synthesis{Final: true, Segment: max(s.writes-1, 0)})
		return nil
	}
	return s.send("", false)
}

func (s *cartesiaStream) send(transcript string, more bool) error {
	o := s.a.o
	b, err := json.Marshal(cartesiaRequest{
		ModelID:      o.Model,
		Transcript:   transcript,
		Voice:        cartesiaVoice{Mode: "id", ID: o.Voice},
		OutputFormat: cartesiaFormat{Container: "raw", Encoding: "pcm_s16le", SampleRate: o.SampleRate},
		ContextID:    s.id,
		Language:     s.lang,
		Continue:     more,
		Flush:        more,
	})
	if err != nil {
		return err
	}
	if err := s.conn.ws.Write(s.ctx, websocket.MessageText, b); err != nil {
		if s.ctx.Err() != nil {
			return s.ctx.Err()
		}
		return &perr.Error{Kind: perr.TTS, Provider: providerCartesia, Class: perr.Transient, AfterAudio: s.hadAudio(), Err: err}
	}
	return nil
}

func (s *cartesiaStream) hadAudio() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.audio
}

// segment maps a server flush ID to its Write index. Called by the reader
// with s.mu held.
func (s *cartesiaStream) segment(flushID int) int {
	switch {
	case flushID >= 1 && flushID <= len(s.flushed):
		return s.flushed[flushID-1]
	case len(s.flushed) > 0:
		return s.flushed[len(s.flushed)-1]
	}
	return 0
}

// handle delivers one server message. Called by the reader only.
func (s *cartesiaStream) handle(m cartesiaResponse) {
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return
	}
	seg := s.segment(m.FlushID)
	s.mu.Unlock()
	switch m.Type {
	case "chunk":
		b, err := base64.StdEncoding.DecodeString(m.Data)
		if err != nil {
			s.fail(&perr.Error{Kind: perr.TTS, Provider: providerCartesia, Class: perr.Protocol, AfterAudio: s.hadAudio(), Err: errors.New("malformed base64 audio")})
			return
		}
		if pcm := s.dec.decode(b); len(pcm) > 0 && s.ctx.Err() == nil {
			s.mu.Lock()
			s.audio = true
			s.mu.Unlock()
			s.sink(provider.Synthesis{PCM: pcm, Segment: seg})
		}
		if m.Done {
			s.finish(provider.Synthesis{PCM: s.dec.flush(), Final: true, Segment: seg})
		}
	case "done":
		s.mu.Lock()
		last := s.last
		s.mu.Unlock()
		s.finish(provider.Synthesis{PCM: s.dec.flush(), Final: true, Segment: max(seg, last)})
	case "error":
		code := perr.CleanCode(m.ErrorCode)
		class := perr.Classify(m.StatusCode, code)
		if class == perr.Protocol {
			class = perr.Transient // the server failed mid-stream
		}
		s.fail(&perr.Error{Kind: perr.TTS, Provider: providerCartesia, Class: class, Status: m.StatusCode, Code: code, AfterAudio: s.hadAudio()})
	}
}

// fail ends the stream with err.
func (s *cartesiaStream) fail(err error) {
	s.finish(provider.Synthesis{Final: true, Err: err, Segment: s.lastSegment()})
}

func (s *cartesiaStream) lastSegment() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.segment(0)
}

// finish delivers the Final chunk once and releases the context.
func (s *cartesiaStream) finish(final provider.Synthesis) {
	s.mu.Lock()
	ended, unwatch := s.ended, s.unwatch
	s.ended = true
	s.mu.Unlock()
	if ended {
		return
	}
	if unwatch != nil {
		unwatch()
	}
	s.conn.remove(s)
	if s.ctx.Err() == nil {
		s.sink(final)
	}
}

// cancel runs once ctx is done: it tells the server to stop the context
// and releases it, delivering nothing more.
func (s *cartesiaStream) cancel() {
	s.mu.Lock()
	ended := s.ended
	s.ended = true
	sent := len(s.flushed) > 0
	s.mu.Unlock()
	if ended {
		return
	}
	s.conn.remove(s)
	if !sent {
		return
	}
	b, _ := json.Marshal(cartesiaCancel{ContextID: s.id, Cancel: true})
	wctx, done := context.WithTimeout(context.Background(), 2*time.Second)
	defer done()
	_ = s.conn.ws.Write(wctx, websocket.MessageText, b)
}
