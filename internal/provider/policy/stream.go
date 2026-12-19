package policy

import (
	"context"
	"errors"
	"sync"
	"time"

	"drkr.io/sorana/audio"
	"drkr.io/sorana/internal/clock"
	"drkr.io/sorana/internal/provider/perr"
	"drkr.io/sorana/internal/provider/transcribe"
	"drkr.io/sorana/provider"
)

// Streaming ASR defaults.
const (
	// DefaultStreamIdle is how long a streaming ASR connection stays open
	// after the last audio, once every commit has its result.
	DefaultStreamIdle = 15 * time.Second
	// DefaultPreRoll is the audio before each speech onset streamed with
	// it.
	DefaultPreRoll = 300 * time.Millisecond
)

// StreamOptions configures the streaming ASR entries.
type StreamOptions struct {
	// IdleTimeout defaults to DefaultStreamIdle.
	IdleTimeout time.Duration
	// PreRoll defaults to DefaultPreRoll; negative streams none.
	PreRoll time.Duration
}

func (o StreamOptions) withDefaults() StreamOptions {
	if o.IdleTimeout <= 0 {
		o.IdleTimeout = DefaultStreamIdle
	}
	if o.PreRoll == 0 {
		o.PreRoll = DefaultPreRoll
	}
	return o
}

// errConnLost fails the commits a connection ended without answering.
var errConnLost = errors.New("connection lost")

// streamPolicy is one Session's pinned streaming ASR provider. It is a
// provider.PartialTranscriber when the provider sends partials.
//
// Audio is streamed only while the listener sends it: from a speech onset,
// with its pre-roll, to the segment's VAD stop. The connection is dialled
// on the first audio, under the Connect deadline, and closed once idle. A
// connection dropped while a segment is streaming is redialled once for
// that segment, without re-sending the audio already sent; the segment's
// transcript then carries the loss as its error. Each commit's final
// result must arrive within BatchDeadline of its audio.
type streamPolicy struct {
	a       *ASR
	e       ASREntry
	session string
}

func (p *streamPolicy) Partials() bool { return p.e.Stream.Partials() }

func (p *streamPolicy) record(e Event) {
	if m := p.a.o.Meter; m != nil {
		e.Kind, e.Provider = perr.ASR, p.e.Name
		m.Record(p.session, e)
	}
}

// fail stamps err with the configured name and cools the provider down
// when err exhausts it.
func (p *streamPolicy) fail(err error) error {
	if err == nil {
		return nil
	}
	if perr.ClassOf(err) == 0 {
		err = &perr.Error{Kind: perr.ASR, Provider: p.e.Name, Class: perr.Transient, Err: err}
	}
	err = stamp(err, perr.ASR, p.e.Name)
	if perr.Exhausting(err) && !perr.IsClass(err, perr.Exhausted) {
		p.a.o.Monitor.Exhaust(perr.ASR, p.e.Name)
	}
	return err
}

func (p *streamPolicy) Open(ctx context.Context, sink func(provider.Transcript)) (provider.TranscribeStream, error) {
	ctx, cancel := context.WithCancel(ctx)
	s := &stream{
		p: p, ctx: ctx, cancel: cancel, sink: sink,
		o:    p.a.o.Stream.withDefaults(),
		wake: make(chan struct{}, 1),
		done: make(chan struct{}),
	}
	go s.run()
	return s, nil
}

type opKind uint8

const (
	opAudio opKind = iota
	opCommit
	opIdle
	opClosed
)

// op is one step for the worker: audio pcm[start:end] whose first dup
// samples are duplicates, a commit, an idle check, or a lost connection.
type op struct {
	kind       opKind
	start, end int
	dup        int
	segment    int
	conn       *streamConn
	err        error
}

// opQueue is the listener's audio and commits in order. Two queues swap
// between the listener and the worker, so steady state does not allocate.
type opQueue struct {
	pcm []int16
	ops []op
}

// segState is the open segment, as the worker streams it.
type segState struct {
	started bool
	// audio and dup count the samples sent, and the duplicates among them.
	audio, dup int
	// sent: audio went out on the current connection.
	sent bool
	// retried: the segment used its one redial.
	retried bool
	// lost is the drop that cost the segment the audio sent before it.
	lost error
	// err failed the segment: the rest of its audio is dropped.
	err error
}

// pending is a commit awaiting its final result.
type pending struct {
	segment    int
	audio, dup int
	lost       error
	timer      clock.Timer
}

// streamConn is one connection and its commits awaiting results.
type streamConn struct {
	c transcribe.StreamConn
	// next is the index of the next commit; commits holds those awaiting
	// results, under stream.rmu.
	next    int
	commits map[int]*pending
}

// stream is one Session's transcription stream. The listener posts audio
// and commits; one worker goroutine dials, streams and commits; results
// arrive on the connection's goroutine and on deadline timers.
type stream struct {
	p      *streamPolicy
	o      StreamOptions
	ctx    context.Context
	cancel context.CancelFunc
	wake   chan struct{}
	done   chan struct{}

	qmu         sync.Mutex
	queue, free opQueue

	// Worker state.
	conn *streamConn
	seg  segState
	idle clock.Timer

	// rmu guards the connections' commits and cur.
	rmu sync.Mutex
	cur *streamConn

	// smu serialises the sink.
	smu  sync.Mutex
	sink func(provider.Transcript)
}

// PreRoll returns the audio before an onset the stream takes.
func (s *stream) PreRoll() time.Duration { return max(s.o.PreRoll, 0) }

func (s *stream) Write(frame audio.Frame) error { return s.WritePreRoll(frame, 0) }

func (s *stream) WritePreRoll(pcm []int16, dup int) error {
	if len(pcm) == 0 {
		return nil
	}
	s.qmu.Lock()
	q := &s.queue
	start := len(q.pcm)
	q.pcm = append(q.pcm, pcm...)
	if n := len(q.ops); dup == 0 && n > 0 && q.ops[n-1].kind == opAudio && q.ops[n-1].end == start {
		q.ops[n-1].end = len(q.pcm)
	} else {
		q.ops = append(q.ops, op{kind: opAudio, start: start, end: len(q.pcm), dup: dup})
	}
	s.qmu.Unlock()
	s.signal()
	return nil
}

func (s *stream) Commit(segment int) error {
	s.post(op{kind: opCommit, segment: segment})
	return nil
}

func (s *stream) Close() error {
	s.cancel()
	<-s.done
	return nil
}

func (s *stream) post(o op) {
	s.qmu.Lock()
	s.queue.ops = append(s.queue.ops, o)
	s.qmu.Unlock()
	s.signal()
}

func (s *stream) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *stream) run() {
	defer close(s.done)
	for {
		select {
		case <-s.wake:
		case <-s.ctx.Done():
			s.shutdown()
			return
		}
		s.qmu.Lock()
		work := s.queue
		s.queue, s.free = s.free, opQueue{}
		s.qmu.Unlock()
		for _, o := range work.ops {
			if s.ctx.Err() != nil {
				break
			}
			s.handle(o, work.pcm)
		}
		work.pcm, work.ops = work.pcm[:0], work.ops[:0]
		s.qmu.Lock()
		s.free = work
		s.qmu.Unlock()
	}
}

func (s *stream) handle(o op, pcm []int16) {
	switch o.kind {
	case opAudio:
		s.audio(pcm[o.start:o.end], o.dup)
		s.armIdle()
	case opCommit:
		s.commit(o.segment)
		s.armIdle()
	case opIdle:
		s.onIdle()
	case opClosed:
		if o.conn == s.conn {
			s.lose(o.err)
		}
	}
}

// audio streams pcm to the open segment, dialling as needed.
func (s *stream) audio(pcm []int16, dup int) {
	seg := &s.seg
	if seg.err != nil {
		return
	}
	if !seg.started {
		seg.started = true
		o, name := s.p.a.o, s.p.e.Name
		if o.Monitor.Exhausted(perr.ASR, name) || (o.Meter != nil && o.Meter.Spent(s.p.session, perr.ASR, name)) {
			seg.err = exhausted(perr.ASR, name)
			return
		}
	}
	for {
		if s.conn == nil {
			if err := s.dial(); err != nil {
				seg.err = err
				return
			}
		}
		err := s.conn.c.Append(pcm)
		if err == nil {
			seg.audio += len(pcm)
			seg.dup += dup
			seg.sent = true
			return
		}
		s.closeConn()
		if !s.redial(s.p.fail(err)) {
			return
		}
	}
}

// redial decides whether the open segment may redial after its
// connection failed with err: once, after a connection error or 5xx.
// Otherwise the segment fails.
func (s *stream) redial(err error) bool {
	seg := &s.seg
	if seg.retried || !perr.IsClass(err, perr.Transient) {
		seg.err = err
		return false
	}
	seg.retried = true
	if seg.sent {
		seg.sent, seg.lost = false, err
	}
	return true
}

// dial opens a connection under the Connect deadline. A connection error
// or 5xx is retried once, if the segment has not used its redial. A
// failed dial, and the redial, are recorded as requests of their own;
// the redial sends no audio again.
func (s *stream) dial() error {
	seg := &s.seg
	for {
		err := s.dialOnce()
		if s.ctx.Err() != nil {
			return s.ctx.Err()
		}
		retry := seg.retried
		if err != nil || retry {
			s.p.record(Event{Retry: retry, Err: err})
		}
		if err == nil {
			return nil
		}
		if retry || !perr.IsClass(err, perr.Transient) {
			return err
		}
		seg.retried = true
	}
}

func (s *stream) dialOnce() error {
	dctx, cancel := context.WithCancelCause(s.ctx)
	defer cancel(nil)
	t := s.p.a.o.Clock.AfterFunc(Connect, func() { cancel(errDeadline) })
	sc := &streamConn{commits: map[int]*pending{}}
	c, err := s.p.e.Stream.Dial(dctx, func(r transcribe.StreamResult) { s.result(sc, r) })
	t.Stop()
	switch {
	case err == nil:
	case errors.Is(context.Cause(dctx), errDeadline):
		return s.p.fail(&perr.Error{Kind: perr.ASR, Class: perr.Timeout})
	case s.ctx.Err() != nil:
		return s.ctx.Err()
	default:
		return s.p.fail(err)
	}
	sc.c = c
	s.conn = sc
	s.rmu.Lock()
	s.cur = sc
	s.rmu.Unlock()
	return nil
}

// lose drops the current connection, which failed with err. A segment
// that had audio on it redials on its next audio, if redial allows.
func (s *stream) lose(err error) {
	s.closeConn()
	if s.seg.sent && s.seg.err == nil {
		s.redial(err)
	}
}

// closeConn closes the current connection. Its commits still awaiting
// results fail as the connection reports Closed.
func (s *stream) closeConn() {
	c := s.conn
	if c == nil {
		return
	}
	s.conn = nil
	s.rmu.Lock()
	if s.cur == c {
		s.cur = nil
	}
	s.rmu.Unlock()
	_ = c.c.Close()
}

// commit ends the open segment.
func (s *stream) commit(segment int) {
	seg := s.seg
	s.seg = segState{}
	switch {
	case seg.err != nil:
		if seg.audio > 0 {
			s.finish(pending{segment: segment, audio: seg.audio, dup: seg.dup, lost: seg.lost}, "", "", seg.err)
		} else {
			s.deliver(provider.Transcript{Segment: segment, Err: seg.err})
		}
	case !seg.sent:
		if seg.audio > 0 {
			// Everything streamed went down with a dropped connection.
			s.finish(pending{segment: segment, audio: seg.audio, dup: seg.dup}, "", "", seg.lost)
		} else {
			s.deliver(provider.Transcript{Segment: segment})
		}
	default:
		// The commit awaits its result before it is sent: a connection
		// may answer from inside Commit.
		c := s.conn
		pd := &pending{segment: segment, audio: seg.audio, dup: seg.dup, lost: seg.lost}
		s.rmu.Lock()
		n := c.next
		c.next++
		c.commits[n] = pd
		s.rmu.Unlock()
		if err := c.c.Commit(); err != nil {
			pd := s.take(c, n)
			s.closeConn()
			if pd != nil {
				s.finish(*pd, "", "", s.p.fail(err))
			}
			return
		}
		d := samplesDuration(seg.audio)
		t := s.p.a.o.Clock.AfterFunc(BatchDeadline(d), func() { s.expire(c, n) })
		s.rmu.Lock()
		if c.commits[n] == pd {
			pd.timer = t
		}
		s.rmu.Unlock()
	}
}

// expire fails commit n of c, which missed its deadline.
func (s *stream) expire(c *streamConn, n int) {
	pd := s.take(c, n)
	if pd != nil {
		s.finish(*pd, "", "", s.p.fail(&perr.Error{Kind: perr.ASR, Class: perr.Timeout}))
	}
}

// take removes commit n of c, or returns nil when it is no longer
// awaited.
func (s *stream) take(c *streamConn, n int) *pending {
	s.rmu.Lock()
	defer s.rmu.Unlock()
	pd := c.commits[n]
	if pd == nil {
		return nil
	}
	delete(c.commits, n)
	if pd.timer != nil {
		pd.timer.Stop()
	}
	return pd
}

// result handles one result of connection c.
func (s *stream) result(c *streamConn, r transcribe.StreamResult) {
	switch {
	case r.Closed:
		err := r.Err
		if err == nil {
			err = errConnLost
		}
		err = s.p.fail(err)
		s.rmu.Lock()
		left := make([]pending, 0, len(c.commits))
		for n, pd := range c.commits {
			if pd.timer != nil {
				pd.timer.Stop()
			}
			left = append(left, *pd)
			delete(c.commits, n)
		}
		s.rmu.Unlock()
		for _, pd := range left {
			s.finish(pd, "", "", err)
		}
		if r.Err != nil {
			s.post(op{kind: opClosed, conn: c, err: err})
		}
	case r.Partial:
		s.rmu.Lock()
		cur := s.cur == c
		s.rmu.Unlock()
		if cur {
			s.deliver(provider.Transcript{Partial: true, Text: r.Text})
		}
	default:
		if pd := s.take(c, r.Commit); pd != nil {
			s.finish(*pd, r.Text, r.Language, s.p.fail(r.Err))
		}
	}
}

// finish records a segment's request and delivers its transcript.
func (s *stream) finish(pd pending, text, lang string, err error) {
	if s.ctx.Err() != nil {
		return
	}
	err = errors.Join(pd.lost, err)
	s.p.record(Event{
		Audio:     samplesDuration(pd.audio),
		Duplicate: samplesDuration(pd.dup),
		Err:       err,
	})
	s.deliver(provider.Transcript{Segment: pd.segment, Text: text, Language: lang, Err: err, Audio: samplesDuration(pd.audio)})
}

func (s *stream) deliver(t provider.Transcript) {
	s.smu.Lock()
	defer s.smu.Unlock()
	if s.ctx.Err() == nil {
		s.sink(t)
	}
}

func (s *stream) armIdle() {
	if s.conn == nil {
		return
	}
	if s.idle == nil {
		s.idle = s.p.a.o.Clock.AfterFunc(s.o.IdleTimeout, func() { s.post(op{kind: opIdle}) })
		return
	}
	s.idle.Reset(s.o.IdleTimeout)
}

// onIdle closes the connection once no segment streams and every commit
// has its result.
func (s *stream) onIdle() {
	c := s.conn
	if c == nil {
		return
	}
	s.rmu.Lock()
	waiting := len(c.commits) > 0
	s.rmu.Unlock()
	if waiting || s.seg.sent {
		s.armIdle()
		return
	}
	s.closeConn()
}

func (s *stream) shutdown() {
	if s.idle != nil {
		s.idle.Stop()
	}
	s.closeConn()
}

func samplesDuration(n int) time.Duration {
	return time.Duration(n) * time.Second / audio.InRate
}
