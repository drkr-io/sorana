package session

import (
	"sync/atomic"
	"time"

	"drkr.io/sorana/audio"
	"drkr.io/sorana/internal/clock"
	"drkr.io/sorana/internal/inbox"
	"drkr.io/sorana/transport"
)

// progressFrames is how often the speaker reports its position: 100 ms.
const progressFrames = 5

// duckShift attenuates a ducked frame by 12 dB: each sample is divided
// by 4.
const duckShift = 2

// speakerCmd is a controller command to the speaker.
type speakerCmd uint8

const (
	// spkChunk: the event is a synthesised chunk, not a command.
	spkChunk speakerCmd = iota
	// spkTick: publish the next frame.
	spkTick
	// spkPause holds gen's frames in the queue; spkResume releases them.
	spkPause
	spkResume
	// spkFlush: gen is no longer active. The speaker drops its frames and
	// reports its final position.
	spkFlush
	// spkReaction: the chunk is a whole Reaction or notice, frame-aligned,
	// under the Reaction Generation gen.
	spkReaction
	// spkHold holds every queued frame while hold is set: the Session is
	// suspended.
	spkHold
)

// speakerEvent is a synthesised chunk, a pacing tick or a controller
// command; one struct so the per-frame path does not box.
type speakerEvent struct {
	cmd   speakerCmd
	gen   uint64 // for commands
	hold  bool   // for spkHold
	chunk chunk
}

// chunk is synthesised audio for one Response under one Generation.
type chunk struct {
	response string
	gen      uint64
	pcm      []int16
	final    bool
}

// queuedFrame is one outbound frame waiting to be published.
type queuedFrame struct {
	response string
	gen      uint64
	pcm      audio.Frame
	final    bool
	// reaction frames are checked against reactGen, are never ducked and
	// are shared: they must not be modified.
	reaction bool
}

// speaker paces 20 ms frames onto the transport. Every frame carries its
// Generation, checked just before it is published: a frame whose
// Generation is not the active one is dropped. The speaker reports
// positions to the controller every 100 ms, and on every pause and flush.
type speaker struct {
	in  *inbox.Inbox[speakerEvent]
	ctl *inbox.Inbox[any]
	clk clock.Clock
	out transport.Transport

	// activeGen is the Generation allowed to publish; the controller
	// stores it before it starts or flushes a Response.
	activeGen atomic.Uint64
	// reactGen is the Generation of the Reaction lane allowed to publish;
	// the controller stores it before a Reaction plays, and 0 to drop it.
	reactGen atomic.Uint64
	// duck attenuates published frames. The listener sets it at the
	// onset of speech during playback; the controller clears it.
	duck atomic.Bool

	// queue holds the frames waiting, oldest first, in qbuf's backing
	// array; frames pushed reuse the space popped ones left.
	queue   []queuedFrame
	qbuf    []queuedFrame
	ticking bool
	// timer paces ticks; it is re-armed, not recreated, every frame.
	timer    clock.Timer
	postTick func()
	// free recycles playback reports the controller has handled, so the
	// per-frame position reports do not allocate.
	free    chan *playback
	held    bool
	next    time.Time // when the next frame is due
	dropped int       // stale frames dropped since the last report
	// paused holds the frames of pausedGen in the queue.
	paused    bool
	pausedGen uint64

	// carry is a chunk's tail shorter than a frame, completed by the
	// next chunk of the same Generation so chunk boundaries add no
	// silence.
	carry     audio.Frame
	carryResp string
	carryGen  uint64

	gen    uint64 // Generation of the last published frame
	pos    int    // samples published under gen
	frames int    // frames published under gen
}

// freeReports bounds the recycled playback reports.
const freeReports = 8

func newSpeaker(cfg Config) *speaker {
	s := &speaker{
		in:   inbox.New[speakerEvent](cfg.Counter),
		clk:  cfg.Clock,
		out:  cfg.Transport,
		free: make(chan *playback, freeReports),
	}
	s.postTick = func() { s.in.Post(inbox.Normal, speakerEvent{cmd: spkTick}) }
	return s
}

// recycle returns a handled report for reuse. It never blocks.
func (s *speaker) recycle(p *playback) {
	select {
	case s.free <- p:
	default:
	}
}

func (s *speaker) handle(e speakerEvent) {
	switch e.cmd {
	case spkTick:
		s.tick()
	case spkPause:
		if e.gen == s.activeGen.Load() {
			s.paused, s.pausedGen = true, e.gen
			s.report(playbackPaused, "", e.gen)
		}
	case spkResume:
		if s.paused && e.gen == s.pausedGen {
			s.paused = false
			s.kick()
		}
	case spkFlush:
		s.drop()
		s.report(playbackFlushed, "", e.gen)
		s.kick()
	case spkReaction:
		s.enqueueReaction(e.chunk)
	case spkHold:
		s.held = e.hold
		if !s.held {
			s.kick()
		}
	default:
		s.enqueue(e.chunk)
	}
}

// enqueueReaction queues a frame-aligned Reaction behind any queued audio.
func (s *speaker) enqueueReaction(c chunk) {
	if c.gen != s.reactGen.Load() {
		s.dropped += len(c.pcm) / audio.OutFrameSamples
		return
	}
	for len(c.pcm) >= audio.OutFrameSamples {
		f := c.pcm[:audio.OutFrameSamples:audio.OutFrameSamples]
		c.pcm = c.pcm[audio.OutFrameSamples:]
		s.queueFrame(queuedFrame{gen: c.gen, pcm: f, final: len(c.pcm) < audio.OutFrameSamples, reaction: true})
	}
	s.kick()
}

// live reports whether f's Generation may still publish.
func (s *speaker) live(f *queuedFrame) bool {
	if f.reaction {
		return f.gen == s.reactGen.Load()
	}
	return f.gen == s.activeGen.Load()
}

func (s *speaker) enqueue(c chunk) {
	if c.gen != s.activeGen.Load() {
		s.dropped += (len(c.pcm) + audio.OutFrameSamples - 1) / audio.OutFrameSamples
		return
	}
	if s.carryGen != c.gen {
		s.carry = s.carry[:0]
	}
	if n := len(s.carry); n > 0 {
		k := copy(s.carry[n:audio.OutFrameSamples], c.pcm)
		s.carry = s.carry[:n+k]
		c.pcm = c.pcm[k:]
		if len(s.carry) == audio.OutFrameSamples {
			s.push(c.response, c.gen, s.carry, c.final && len(c.pcm) == 0)
			s.carry = nil
		}
	}
	for len(c.pcm) >= audio.OutFrameSamples {
		f := c.pcm[:audio.OutFrameSamples:audio.OutFrameSamples]
		c.pcm = c.pcm[audio.OutFrameSamples:]
		s.push(c.response, c.gen, f, c.final && len(c.pcm) == 0)
	}
	if len(c.pcm) > 0 {
		if s.carry == nil {
			s.carry = make(audio.Frame, 0, audio.OutFrameSamples)
		}
		s.carry = append(s.carry, c.pcm...)
		s.carryResp, s.carryGen = c.response, c.gen
	}
	if c.final {
		switch n := len(s.carry); {
		case n > 0:
			// Zero-pad the Response's last frame.
			f := s.carry[:audio.OutFrameSamples]
			clear(f[n:])
			s.push(c.response, c.gen, f, true)
			s.carry = nil
		case len(s.queue) > 0 && s.queue[len(s.queue)-1].gen == c.gen:
			s.queue[len(s.queue)-1].final = true
		default:
			// Every frame was already published.
			s.report(playbackFinished, c.response, c.gen)
		}
	}
	s.kick()
}

func (s *speaker) push(response string, gen uint64, f audio.Frame, final bool) {
	s.queueFrame(queuedFrame{response: response, gen: gen, pcm: f, final: final})
}

// queueFrame appends f to the queue. When the queue reaches the end of
// its backing array, it moves back to the front over the frames already
// popped before the array grows.
func (s *speaker) queueFrame(f queuedFrame) {
	if len(s.queue) == cap(s.queue) && len(s.queue) < cap(s.qbuf) {
		all := s.qbuf[:cap(s.qbuf)]
		n := copy(all, s.queue)
		clear(all[n:])
		s.queue = all[:n]
	}
	s.queue = append(s.queue, f)
	if cap(s.queue) > cap(s.qbuf) {
		s.qbuf = s.queue[:0]
	}
}

// kick starts pacing if frames are waiting.
func (s *speaker) kick() {
	if !s.ticking && !s.held && len(s.queue) > 0 {
		s.ticking = true
		s.next = s.clk.Now()
		s.tick()
	}
}

// drop discards queued frames of inactive Generations up to the first
// live one.
func (s *speaker) drop() {
	for len(s.queue) > 0 && !s.live(&s.queue[0]) {
		s.pop()
		s.dropped++
	}
	if s.carryGen != s.activeGen.Load() {
		s.carry = s.carry[:0]
	}
}

// tick publishes the next live frame and re-arms itself while frames
// remain. Deadlines are absolute, so a slow handler does not drift.
func (s *speaker) tick() {
	s.drop()
	active := s.activeGen.Load()
	if len(s.queue) == 0 || s.held || !s.queue[0].reaction && s.paused && s.pausedGen == active {
		s.ticking = false
		return
	}
	f := s.pop()
	if !f.reaction {
		s.paused = false
	}
	if !f.reaction && s.duck.Load() {
		for i := range f.pcm {
			f.pcm[i] >>= duckShift
		}
	}
	if err := s.out.Publish(f.pcm); err != nil {
		s.dropped++
	}
	if f.gen != s.gen {
		s.gen, s.pos, s.frames = f.gen, 0, 0
	}
	s.pos += len(f.pcm)
	s.frames++

	switch {
	case f.final:
		s.report(playbackFinished, f.response, f.gen)
	case s.frames == 1:
		s.report(playbackStarted, f.response, f.gen)
	case s.frames%progressFrames == 0:
		s.report(playbackProgress, f.response, f.gen)
	}

	if len(s.queue) == 0 {
		s.ticking = false
		return
	}
	s.next = s.next.Add(audio.FrameDuration)
	// The timer has fired: this tick is its event.
	if d := s.next.Sub(s.clk.Now()); s.timer == nil {
		s.timer = s.clk.AfterFunc(d, s.postTick)
	} else {
		s.timer.Reset(d)
	}
}

// report posts gen's position to the controller.
func (s *speaker) report(kind playbackKind, response string, gen uint64) {
	var p *playback
	select {
	case p = <-s.free:
	default:
		p = new(playback)
	}
	*p = playback{
		kind: kind, response: response, gen: gen,
		samples: s.positionOf(gen), dropped: s.dropped,
	}
	s.ctl.Post(inbox.Normal, p)
	s.dropped = 0
}

// positionOf returns the samples published under gen.
func (s *speaker) positionOf(gen uint64) int {
	if gen == s.gen {
		return s.pos
	}
	return 0
}

func (s *speaker) pop() queuedFrame {
	f := s.queue[0]
	s.queue[0] = queuedFrame{}
	s.queue = s.queue[1:]
	if len(s.queue) == 0 {
		s.queue = s.qbuf[:0]
	}
	return f
}
