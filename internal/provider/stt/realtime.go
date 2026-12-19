package stt

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"drkr.io/sorana/audio"
	"drkr.io/sorana/internal/dsp"
	"drkr.io/sorana/internal/provider/langtag"
	"drkr.io/sorana/internal/provider/perr"
	"drkr.io/sorana/internal/provider/transcribe"
	"drkr.io/sorana/provider"
)

const providerRealtime = "openai-realtime"

const (
	// realtimeRate is the protocol's PCM rate.
	realtimeRate = 24000
	// realtimeMinCommit is the least audio the protocol commits: a
	// shorter segment is cleared instead and transcribes as nothing.
	realtimeMinCommit = realtimeRate / 10
	// realtimeMaxMessage bounds one server event.
	realtimeMaxMessage = 1 << 20
	// realtimeWriteTimeout bounds one client event's write on the
	// network.
	realtimeWriteTimeout = 5 * time.Second
	// errCommitEmpty is the error code of a commit with no audio left,
	// such as after the server committed the buffer itself.
	errCommitEmpty = "input_audio_buffer_commit_empty"
)

// RealtimeOptions configures an OpenAI Realtime transcription adapter.
type RealtimeOptions struct {
	// URL is the Realtime WebSocket endpoint, such as
	// "wss://api.openai.com/v1/realtime"; intent=transcription is added.
	// Servers that take the model and language as query parameters, such
	// as Speaches, get them in the URL too.
	URL      string
	Model    string
	Language string
	// APIKey is sent as a Bearer token; empty sends none.
	APIKey string
	// Partials: the server sends transcript deltas. Speaches sends only
	// final transcripts.
	Partials bool
	// Client dials the WebSocket; nil uses http.DefaultClient.
	Client *http.Client
}

// Realtime transcribes over the OpenAI Realtime protocol in transcription
// mode: one WebSocket per connection, configured by session.update with
// manual turn detection, 24 kHz PCM appended with
// input_audio_buffer.append, and each segment ended by
// input_audio_buffer.commit. Deltas are partial results; each committed
// item's completed transcript is the commit's final result. Server-side
// commits (a server that keeps its own VAD on) join the segment they fell
// in. It is a transcribe.StreamDialer.
type Realtime struct {
	o      RealtimeOptions
	url    string
	update []byte
}

// NewRealtime returns a Realtime adapter.
func NewRealtime(o RealtimeOptions) (*Realtime, error) {
	u, err := url.Parse(o.URL)
	if err != nil || (u.Scheme != "ws" && u.Scheme != "wss") || u.Host == "" {
		return nil, errors.New("stt: realtime URL must be a ws or wss URL")
	}
	q := u.Query()
	q.Set("intent", "transcription")
	u.RawQuery = q.Encode()
	a := &Realtime{o: o, url: u.String()}
	update, err := a.sessionUpdate(o.Language)
	if err != nil {
		return nil, err
	}
	a.update = update
	return a, nil
}

// sessionUpdate is the session.update configuring a connection, with
// lang as the transcription language if set.
func (a *Realtime) sessionUpdate(lang string) ([]byte, error) {
	tr := map[string]any{}
	if a.o.Model != "" {
		tr["model"] = a.o.Model
	}
	if lang != "" {
		tr["language"] = lang
	}
	return json.Marshal(map[string]any{
		"type": "session.update",
		"session": map[string]any{
			"type": "transcription",
			"audio": map[string]any{"input": map[string]any{
				"format":         map[string]any{"type": "audio/pcm", "rate": realtimeRate},
				"transcription":  tr,
				"turn_detection": nil,
			}},
		},
	})
}

// Partials reports whether the server sends transcript deltas.
func (a *Realtime) Partials() bool { return a.o.Partials }

func connError(err error) *perr.Error {
	return &perr.Error{Kind: perr.ASR, Provider: providerRealtime, Class: perr.Transient, Err: perr.StripURL(err)}
}

// Dial opens a connection and configures its session, in the Session's
// language if ctx carries a hint, else the configured one.
func (a *Realtime) Dial(ctx context.Context, sink func(transcribe.StreamResult)) (transcribe.StreamConn, error) {
	update := a.update
	if lang := langtag.Primary(provider.LanguageHintOf(ctx).Get()); lang != "" && lang != a.o.Language {
		u, err := a.sessionUpdate(lang)
		if err != nil {
			return nil, err
		}
		update = u
	}
	h := http.Header{}
	if a.o.APIKey != "" {
		h.Set("Authorization", "Bearer "+a.o.APIKey)
	}
	ws, resp, err := websocket.Dial(ctx, a.url, &websocket.DialOptions{HTTPClient: a.o.Client, HTTPHeader: h})
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if resp != nil && resp.StatusCode != http.StatusSwitchingProtocols {
			if resp.Body != nil {
				defer func() { _ = resp.Body.Close() }()
			}
			return nil, perr.StatusError(perr.ASR, providerRealtime, resp)
		}
		return nil, connError(err)
	}
	ws.SetReadLimit(realtimeMaxMessage)
	if err := ws.Write(ctx, websocket.MessageText, update); err != nil {
		_ = ws.CloseNow()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, connError(err)
	}
	rs, err := dsp.NewResampler(audio.InRate, realtimeRate)
	if err != nil {
		_ = ws.CloseNow()
		return nil, err
	}
	cctx, stop := context.WithCancel(context.Background())
	c := &realtimeConn{
		a: a, ws: ws, ctx: cctx, stop: stop, sink: sink, rs: rs,
		done:    make(chan struct{}),
		items:   map[string]*rtItem{},
		entries: map[int][]string{},
	}
	go c.read()
	return c, nil
}

// rtItem is one input audio item the server committed or is
// transcribing.
type rtItem struct {
	text string
	done bool
	err  error
	// entry is the commit the item belongs to; -1 while it belongs to the
	// open segment.
	entry int
}

// realtimeConn is one connection. The writer (Append, Commit, Close)
// and the reader share the item state under mu; smu serialises the sink.
type realtimeConn struct {
	a    *Realtime
	ws   *websocket.Conn
	ctx  context.Context
	stop context.CancelFunc
	done chan struct{}

	// Writer only.
	rs      *dsp.Resampler
	out     []int16
	msg     []byte
	sent    int // samples at realtimeRate since the last commit
	commits int

	closing atomic.Bool

	mu sync.Mutex
	// queue holds the commits sent and not yet acknowledged, in order.
	queue []int
	// items maps item IDs to their state; open lists the open segment's
	// items in arrival order, auto those of them the server committed.
	items map[string]*rtItem
	open  []string
	auto  []string
	// entries holds each commit awaiting its items' transcripts.
	entries map[int][]string

	smu  sync.Mutex
	sink func(transcribe.StreamResult)
}

const appendHead = `{"type":"input_audio_buffer.append","audio":"`

// Append resamples pcm to 24 kHz and appends it to the input buffer.
func (c *realtimeConn) Append(pcm []int16) error {
	if n := c.rs.OutLen(len(pcm)); cap(c.out) < n {
		c.out = make([]int16, n)
	}
	out := c.out[:c.rs.Process(c.out[:cap(c.out)], pcm)]
	if len(out) == 0 {
		return nil
	}
	raw := 2 * len(out)
	need := len(appendHead) + base64.StdEncoding.EncodedLen(raw) + 2 + raw
	if cap(c.msg) < need {
		c.msg = make([]byte, 0, need)
	}
	// The PCM bytes go at the end of the buffer, past the message.
	buf := c.msg[:need]
	pcmBytes := buf[need-raw:]
	for i, v := range out {
		binary.LittleEndian.PutUint16(pcmBytes[2*i:], uint16(v))
	}
	m := append(buf[:0], appendHead...)
	n := len(m)
	m = m[:n+base64.StdEncoding.EncodedLen(raw)]
	base64.StdEncoding.Encode(m[n:], pcmBytes)
	m = append(m, '"', '}')
	if err := c.write(m); err != nil {
		return err
	}
	c.sent += len(out)
	return nil
}

// Commit ends the segment. A segment shorter than the protocol accepts
// is cleared and answered at once.
func (c *realtimeConn) Commit() error {
	n := c.commits
	c.commits++
	if c.sent < realtimeMinCommit {
		c.sent = 0
		c.mu.Lock()
		// Deltas of the cleared audio's item are dropped with it.
		for _, id := range c.open {
			if it := c.items[id]; it.entry < 0 && !slices.Contains(c.auto, id) {
				delete(c.items, id)
			}
		}
		c.open = c.open[:0]
		r := c.attach(n, "")
		c.mu.Unlock()
		if r != nil {
			c.emit(*r)
		}
		return c.write([]byte(`{"type":"input_audio_buffer.clear"}`))
	}
	c.sent = 0
	c.mu.Lock()
	c.queue = append(c.queue, n)
	c.mu.Unlock()
	return c.write([]byte(`{"type":"input_audio_buffer.commit"}`))
}

func (c *realtimeConn) write(m []byte) error {
	ctx, cancel := context.WithTimeout(c.ctx, realtimeWriteTimeout)
	defer cancel()
	if err := c.ws.Write(ctx, websocket.MessageText, m); err != nil {
		return connError(err)
	}
	return nil
}

// Close closes the connection and waits for the reader.
func (c *realtimeConn) Close() error {
	c.closing.Store(true)
	c.stop()
	_ = c.ws.CloseNow()
	<-c.done
	return nil
}

type rtError struct {
	Type    string `json:"type"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

type rtEvent struct {
	Type       string   `json:"type"`
	ItemID     string   `json:"item_id"`
	Delta      string   `json:"delta"`
	Transcript string   `json:"transcript"`
	Error      *rtError `json:"error"`
}

// read handles server events until the connection fails or closes.
func (c *realtimeConn) read() {
	defer close(c.done)
	err := c.serve()
	c.stop()
	_ = c.ws.CloseNow()
	if c.closing.Load() {
		err = nil
	}
	c.emit(transcribe.StreamResult{Closed: true, Err: err})
}

func (c *realtimeConn) serve() error {
	for {
		_, b, err := c.ws.Read(c.ctx)
		if err != nil {
			// A close reason is provider free text: keep only its status.
			var ce websocket.CloseError
			if errors.As(err, &ce) {
				err = fmt.Errorf("closed with status %d", ce.Code)
			}
			return connError(err)
		}
		var e rtEvent
		if json.Unmarshal(b, &e) != nil {
			return &perr.Error{Kind: perr.ASR, Provider: providerRealtime, Class: perr.Protocol, Err: errors.New("malformed event")}
		}
		if err := c.handle(e); err != nil {
			return err
		}
	}
}

func (c *realtimeConn) handle(e rtEvent) error {
	var r *transcribe.StreamResult
	c.mu.Lock()
	switch e.Type {
	case "input_audio_buffer.committed":
		c.item(e.ItemID)
		if len(c.queue) == 0 {
			// The server committed on its own: the item stays with the
			// open segment.
			c.auto = append(c.auto, e.ItemID)
			break
		}
		n := c.queue[0]
		c.queue = c.queue[1:]
		r = c.attach(n, e.ItemID)
	case "conversation.item.input_audio_transcription.delta":
		it := c.item(e.ItemID)
		if it.entry >= 0 || it.done {
			break
		}
		it.text += e.Delta
		if c.a.o.Partials {
			r = &transcribe.StreamResult{Partial: true, Text: c.openText()}
		}
	case "conversation.item.input_audio_transcription.completed":
		it := c.item(e.ItemID)
		it.text, it.done = e.Transcript, true
		r = c.complete(it.entry)
	case "conversation.item.input_audio_transcription.failed":
		it := c.item(e.ItemID)
		it.done, it.err = true, rtErr(e.Error)
		r = c.complete(it.entry)
	case "error":
		if commitEmpty(e.Error) {
			// The commit found the buffer empty: only the server's own
			// commits, if any, make up the segment. With no commit
			// waiting, a server commit racing ours was taken for its
			// answer and the segment already has it.
			if len(c.queue) > 0 {
				n := c.queue[0]
				c.queue = c.queue[1:]
				r = c.attach(n, "")
			}
			break
		}
		c.mu.Unlock()
		return rtErr(e.Error)
	}
	c.mu.Unlock()
	if r != nil {
		c.emit(*r)
	}
	return nil
}

// item returns the state of item id, adding it to the open segment when
// new. It runs under mu.
func (c *realtimeConn) item(id string) *rtItem {
	it := c.items[id]
	if it == nil {
		it = &rtItem{entry: -1}
		c.items[id] = it
		c.open = append(c.open, id)
	}
	return it
}

// attach gives commit n the server's own commits since the last one and
// the item id it committed (none when empty), and returns its result if
// already complete. It runs under mu.
func (c *realtimeConn) attach(n int, id string) *transcribe.StreamResult {
	items := append([]string(nil), c.auto...)
	if id != "" {
		items = append(items, id)
	}
	c.auto = c.auto[:0]
	keep := c.open[:0]
	for _, o := range c.open {
		if !slices.Contains(items, o) {
			keep = append(keep, o)
		}
	}
	c.open = keep
	for _, it := range items {
		c.items[it].entry = n
	}
	c.entries[n] = items
	return c.complete(n)
}

// complete returns commit n's result once all its items are done, and
// forgets them. It runs under mu.
func (c *realtimeConn) complete(n int) *transcribe.StreamResult {
	items, ok := c.entries[n]
	if n < 0 || !ok {
		return nil
	}
	for _, id := range items {
		if !c.items[id].done {
			return nil
		}
	}
	parts := make([]string, 0, len(items))
	var errs error
	for _, id := range items {
		it := c.items[id]
		if t := strings.TrimSpace(it.text); t != "" {
			parts = append(parts, t)
		}
		errs = errors.Join(errs, it.err)
		delete(c.items, id)
	}
	delete(c.entries, n)
	return &transcribe.StreamResult{Commit: n, Text: strings.Join(parts, " "), Err: errs}
}

// openText is the open segment's transcript so far. It runs under mu.
func (c *realtimeConn) openText() string {
	var b strings.Builder
	for _, id := range c.open {
		if t := strings.TrimSpace(c.items[id].text); t != "" {
			if b.Len() > 0 {
				b.WriteByte(' ')
			}
			b.WriteString(t)
		}
	}
	return b.String()
}

func (c *realtimeConn) emit(r transcribe.StreamResult) {
	c.smu.Lock()
	defer c.smu.Unlock()
	c.sink(r)
}

// commitEmpty reports a commit refused for lack of audio. Servers without
// the error code say so only in their message.
func commitEmpty(e *rtError) bool {
	if e == nil {
		return false
	}
	return e.Code == errCommitEmpty ||
		(e.Type == "invalid_request_error" && e.Code == "" && strings.Contains(strings.ToLower(e.Message), "buffer"))
}

// rtErr classifies a server error, keeping only its code.
func rtErr(e *rtError) *perr.Error {
	if e == nil {
		return &perr.Error{Kind: perr.ASR, Provider: providerRealtime, Class: perr.Protocol}
	}
	code := perr.CleanCode(e.Code)
	if code == "" {
		code = perr.CleanCode(e.Type)
	}
	class := perr.Protocol
	switch {
	case perr.Classify(0, e.Code) == perr.RateLimited:
		class = perr.RateLimited
	case e.Type == "server_error":
		class = perr.Transient
	case strings.HasSuffix(e.Type, "_error"):
		class = perr.Rejected
	}
	return &perr.Error{Kind: perr.ASR, Provider: providerRealtime, Class: class, Code: code}
}
