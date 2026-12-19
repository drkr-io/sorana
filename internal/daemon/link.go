package daemon

import (
	"log/slog"
	"slices"
	"sync"
	"time"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/clock"
	"drkr.io/sorana/internal/inbox"
	"drkr.io/sorana/internal/session"
)

// Defaults of the per-Session edge to the Agent. Neither the spec nor ADR
// 0004 gives values. The bound is far above any burst a Session produces
// while its Agent reads; the deadline matches a keepalive interval, so a
// stalled reader is treated no faster than a dead connection.
const (
	defaultEdgeBound    = 256
	defaultEdgeDeadline = 10 * time.Second
)

// edge configures a link's edge to the Agent's connection.
type edge struct {
	// bound is how many of the Session's messages may wait in the
	// connection's send queue; later ones wait in the replay ring.
	bound int
	// deadline is how long the edge may stay full before the Session
	// treats its Agent as disconnected.
	deadline time.Duration
	clk      clock.Clock
	log      *slog.Logger
}

// Protocol feature flags this engine supports, announced in HelloAck.
const featureResume = "resume"

var engineFeatures = []string{featureResume, featureUsageSummary, featureUsageReport, featureDrafts}

// link carries one Session's engine-to-Agent messages. It keeps the
// newest of them in a bounded replay ring for resume, forwards them to the
// Agent's connection while one is attached, and tells the Session when
// its Agent is lost, back or gone. The Session is bound to the Principal,
// so a link outlives connections.
type link struct {
	id   string
	edge edge

	mu   sync.Mutex
	sess *session.Session // nil until the Session has started
	conn *agentConn       // nil while no connection carries the Session
	// away: the connection was lost and the Session is in its Grace
	// window. gone: the Session ends without its Agent.
	away, gone bool

	// ring holds the newest messages, oldest at head.
	ring    []*soranav1.EngineMessage
	head, n int
	// evicted is the seq of the newest message that left the ring;
	// newest is the seq of the newest message.
	evicted, newest uint64

	// The edge: queued of the Session's messages wait in conn's send
	// queue; fwd is the seq of the last one handed to it. Messages after
	// fwd wait in the ring while the edge is full. stall fires once the
	// edge has stayed full for the deadline; stallToken makes a stale
	// firing a no-op.
	queued     int
	fwd        uint64
	stall      clock.Timer
	stallToken uint64
}

func newLink(id string, size int, e edge, conn *agentConn) *link {
	return &link{id: id, edge: e, ring: make([]*soranav1.EngineMessage, size), conn: conn}
}

// emit records m in the ring and forwards it to the attached connection
// while the edge has room. It is the Session's Agent callback, so it never
// blocks.
func (l *link) emit(m *soranav1.EngineMessage) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.gone {
		return
	}
	if l.n == len(l.ring) {
		l.evicted = l.ring[l.head].GetSeq()
		l.ring[l.head] = nil
		l.head = (l.head + 1) % len(l.ring)
		l.n--
	}
	l.ring[(l.head+l.n)%len(l.ring)] = m
	l.n++
	prev := l.newest
	l.newest = m.GetSeq()
	if l.conn == nil {
		return
	}
	if l.evicted > l.fwd {
		// Messages the connection never got left the ring: it cannot
		// catch up, so the Agent has to resume.
		l.edge.log.Warn("agent edge backlog overflowed the replay ring: disconnecting session", "session", l.id)
		l.loseLocked()
		return
	}
	if l.fwd == prev && l.queued < l.edge.bound {
		// Nothing waits in the ring before m.
		l.forward(m)
		return
	}
	l.pump()
}

// forward hands m to the connection's send queue.
func (l *link) forward(m *soranav1.EngineMessage) {
	l.queued++
	l.fwd = m.GetSeq()
	l.conn.out.Post(inbox.Normal, outbound{m: m, l: l})
	l.watchStall()
}

// pump forwards the ring's messages after fwd while the edge has room.
func (l *link) pump() {
	for i := 0; i < l.n && l.queued < l.edge.bound; i++ {
		if m := l.ring[(l.head+i)%len(l.ring)]; m.GetSeq() > l.fwd {
			l.forward(m)
		}
	}
	l.watchStall()
}

// watchStall arms the stall deadline while the edge is full and disarms
// it once it has room.
func (l *link) watchStall() {
	full := l.queued >= l.edge.bound
	switch {
	case full && l.stall == nil:
		l.stallToken++
		tok, c := l.stallToken, l.conn
		l.stall = l.edge.clk.AfterFunc(l.edge.deadline, func() { l.stalled(c, tok) })
	case !full && l.stall != nil:
		l.stopStall()
	}
}

func (l *link) stopStall() {
	if l.stall == nil {
		return
	}
	l.stallToken++
	l.stall.Stop()
	l.stall = nil
}

// stalled treats c as disconnected for this Session if the edge is still
// full at the deadline.
func (l *link) stalled(c *agentConn, token uint64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if token != l.stallToken || l.conn != c {
		return
	}
	l.stall = nil
	l.edge.log.Warn("agent edge full past its deadline: disconnecting session", "session", l.id,
		"deadline", l.edge.deadline)
	l.loseLocked()
}

// sent reports that c sent one of the Session's messages.
func (l *link) sent(c *agentConn) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.conn != c {
		return // the Session left c; its count no longer matters
	}
	l.queued--
	l.pump()
}

// bind hands the started Session to the link, and tells it what happened
// to its Agent while it was starting.
func (l *link) bind(s *session.Session) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sess = s
	switch {
	case l.gone:
		s.AgentGone()
	case l.away:
		s.AgentLost()
	}
}

// lose detaches c if it carries the Session; the Grace window starts.
func (l *link) lose(c *agentConn) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if c == nil || l.conn != c {
		return
	}
	l.loseLocked()
}

// loseLocked detaches the connection and starts the Grace window.
func (l *link) loseLocked() {
	l.conn = nil
	l.queued = 0
	l.stopStall()
	l.away = true
	if l.sess != nil {
		l.sess.AgentLost()
	}
}

// resume replays to c the messages after lastSeq and attaches c. It fails
// when the ring no longer holds every message after lastSeq, lastSeq is
// beyond the newest message, or the Session is ending.
func (l *link) resume(c *agentConn, lastSeq uint64) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.gone || lastSeq < l.evicted || lastSeq > l.newest {
		return false
	}
	l.stopStall()
	l.conn, l.queued, l.fwd = c, 0, lastSeq
	l.pump()
	if l.away {
		l.away = false
		if l.sess != nil {
			l.sess.AgentResumed()
		}
	}
	return true
}

// end ends the Session without its Agent: its goodbye plays and the call
// ends.
func (l *link) end() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.gone {
		return
	}
	l.gone, l.conn = true, nil
	l.stopStall()
	clear(l.ring)
	l.n = 0
	if l.sess != nil {
		l.sess.AgentGone()
	}
}

// takeOver moves every Session to c, the Principal's new connection,
// replacing old: each Session named in hello's resume list is resumed on
// c, every other one ends. A resume that fails is answered with
// session.error. Call it with d.mu held.
func (d *Daemon) takeOver(old, c *agentConn, hello *soranav1.Hello) {
	want := make(map[string]uint64, len(hello.GetResume()))
	for _, r := range hello.GetResume() {
		want[r.GetSessionId()] = r.GetLastSeq()
	}
	for id, l := range d.links {
		l.lose(old)
		last, ok := want[id]
		delete(want, id)
		switch {
		case !ok:
			d.log.Info("session not resumed: ending", "session", id)
			l.end()
		case l.resume(c, last):
			d.log.Info("session resumed", "session", id)
		default:
			d.log.Info("session resume rejected: ending", "session", id)
			c.post(sessionError(id, soranav1.SessionErrorCode_SESSION_ERROR_CODE_RESUME_REJECTED,
				"messages after last_seq are no longer available"))
			l.end()
		}
	}
	for id := range want {
		c.post(sessionError(id, soranav1.SessionErrorCode_SESSION_ERROR_CODE_SESSION_UNKNOWN,
			"no such session"))
	}
}

// resumeNegotiated reports whether hello may resume Sessions: the Agent
// announces the resume feature, which this engine supports.
func resumeNegotiated(hello *soranav1.Hello) bool {
	return slices.Contains(hello.GetFeatures(), featureResume)
}

// sessionError is a daemon-made session.error about Session id. It is not
// part of the Session's seq order, so its seq is 0.
func sessionError(id string, code soranav1.SessionErrorCode, msg string) *soranav1.EngineMessage {
	return &soranav1.EngineMessage{SessionId: id, Payload: &soranav1.EngineMessage_SessionError{SessionError: &soranav1.SessionError{
		Code: code, RefId: id, Message: msg,
	}}}
}
