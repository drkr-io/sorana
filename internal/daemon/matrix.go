package daemon

import (
	"context"
	"crypto/rand"
	"fmt"
	"sync"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/calltransport"
	"drkr.io/sorana/internal/clock"
	"drkr.io/sorana/internal/core"
	"drkr.io/sorana/internal/matrix"
	"drkr.io/sorana/internal/session"
	"drkr.io/sorana/internal/transport/livekit"
)

// callMedia is a Matrix call's transport, whose keys the adapter sets.
type callMedia interface {
	calltransport.Connected
	InstallLocalKey(index uint32, secret []byte) error
	ActivateLocalKey(index uint32) error
	SetRemoteKey(identity string, index uint32, secret []byte) error
	ForgetParticipant(identity string)
}

// matrixHost runs the Matrix adapter's calls: it rings the Agent and
// starts accepted calls' Sessions.
type matrixHost struct {
	d       *Daemon
	adapter *matrix.Adapter

	// media builds a call's transport, reporting its events to onEvent.
	media func(at matrix.Attach, onEvent func(livekit.Event)) (callMedia, error)

	mu    sync.Mutex
	rings map[string]*pendingRing
	// dialKeys are the call.dial idempotency keys of the last
	// dialKeyTTL; dialing the dials ringing, by Session ID.
	dialKeys map[dialKey]*dialEntry
	dialing  map[string]*dialEntry
}

// pendingRing is a call.ring the Agent has not answered.
type pendingRing struct {
	agent  *agentConn
	answer func(matrix.Answer)
	timer  clock.Timer
}

func (p *pendingRing) stop() {
	if p.timer != nil {
		p.timer.Stop()
	}
}

// newMatrix builds the Matrix adapter when Matrix is configured.
func (d *Daemon) newMatrix() error {
	if d.cfg.Matrix == nil {
		return nil
	}
	h := &matrixHost{
		d: d, rings: map[string]*pendingRing{}, media: d.livekitMedia,
		dialKeys: map[dialKey]*dialEntry{}, dialing: map[string]*dialEntry{},
	}
	a, err := matrix.New(matrix.Options{Config: d.cfg.Matrix, Host: h, Clock: d.clk, Log: d.log, SyncHealth: d.health.matrixSync})
	if err != nil {
		return err
	}
	h.adapter = a
	d.matrix = h
	return nil
}

// runMatrix runs the Matrix adapter until ctx is done; the returned
// channel is closed once it has left every call.
func (d *Daemon) runMatrix(ctx context.Context) <-chan struct{} {
	done := make(chan struct{})
	if d.matrix == nil {
		close(done)
		return done
	}
	go func() {
		defer close(done)
		if err := d.matrix.adapter.Run(ctx); err != nil {
			d.log.Error("matrix adapter stopped; incoming Matrix calls are not answered", "err", err)
		}
	}()
	return done
}

// postAgent sends a message that belongs to no Session's edge to the
// connected Agent, if any.
func (d *Daemon) postAgent(m *soranav1.EngineMessage) {
	d.mu.Lock()
	a := d.agent
	d.mu.Unlock()
	if a != nil {
		a.post(m)
	}
}

func ending(id string, reason soranav1.SessionStateReason) *soranav1.EngineMessage {
	return &soranav1.EngineMessage{SessionId: id, Payload: &soranav1.EngineMessage_SessionState{
		SessionState: &soranav1.SessionState{State: soranav1.SessionStateKind_SESSION_STATE_KIND_ENDING, Reason: reason},
	}}
}

func (h *matrixHost) take(id string) *pendingRing {
	h.mu.Lock()
	defer h.mu.Unlock()
	p := h.rings[id]
	delete(h.rings, id)
	return p
}

// Ring sends call.ring under a new Session ID and waits for the Agent's
// answer, the ring timeout or the caller giving up.
func (h *matrixHost) Ring(r matrix.Ring, answer func(matrix.Answer)) func() {
	d := h.d
	d.mu.Lock()
	agent, closed := d.agent, d.closed
	d.mu.Unlock()
	if agent == nil || closed {
		answer(matrix.Answer{})
		return func() {}
	}
	id := rand.Text()
	p := &pendingRing{agent: agent, answer: answer}
	h.mu.Lock()
	h.rings[id] = p
	h.mu.Unlock()
	agent.post(&soranav1.EngineMessage{SessionId: id, Payload: &soranav1.EngineMessage_CallRing{CallRing: &soranav1.CallRing{
		Metadata: r.Metadata, Caller: r.Caller, TimeoutMs: uint64(r.Timeout.Milliseconds()),
	}}})
	if r.Timeout > 0 {
		h.mu.Lock()
		if h.rings[id] == p {
			p.timer = d.clk.AfterFunc(r.Timeout, func() {
				if h.take(id) == p {
					d.postAgent(ending(id, soranav1.SessionStateReason_SESSION_STATE_REASON_RING_TIMEOUT))
					answer(matrix.Answer{})
				}
			})
		}
		h.mu.Unlock()
	}
	return func() {
		if h.take(id) == p {
			p.stop()
			d.postAgent(ending(id, soranav1.SessionStateReason_SESSION_STATE_REASON_CALL_ENDED))
		}
	}
}

// answer takes the Agent's call.accept or call.reject of a pending ring,
// or its session.hangup of a ringing dial; false if m is none of these or
// names no pending ring or dial.
func (h *matrixHost) answer(id string, m *soranav1.AgentMessage) bool {
	if m.GetSessionHangup() != nil {
		return h.hangupDial(id)
	}
	accept, reject := m.GetCallAccept(), m.GetCallReject()
	if accept == nil && reject == nil {
		return false
	}
	p := h.take(id)
	if p == nil {
		return false
	}
	p.stop()
	if accept != nil {
		p.answer(matrix.Answer{Accepted: true, SessionID: id, Language: accept.GetLanguage()})
	} else {
		p.answer(matrix.Answer{})
	}
	return true
}

// lose rejects the rings sent on c, whose connection ended.
func (h *matrixHost) lose(c *agentConn) {
	h.mu.Lock()
	var lost []*pendingRing
	for id, p := range h.rings {
		if p.agent == c {
			delete(h.rings, id)
			lost = append(lost, p)
		}
	}
	h.mu.Unlock()
	for _, p := range lost {
		p.stop()
		p.answer(matrix.Answer{})
	}
}

// livekitMedia is the LiveKit transport of a Matrix call.
func (d *Daemon) livekitMedia(at matrix.Attach, onEvent func(livekit.Event)) (callMedia, error) {
	return livekit.New(livekit.Config{
		Endpoints: at.Endpoints,
		Encrypted: at.Encrypted,
		Clock:     d.clk,
		OnEvent:   onEvent,
		Log:       d.log,
	})
}

// Attach starts the accepted call's Session on a LiveKit transport whose
// keys the adapter manages.
func (h *matrixHost) Attach(_ context.Context, at matrix.Attach) (matrix.Call, error) {
	d := h.d
	h.dialled(at.SessionID)
	r := &matrixRoster{user: at.User, self: at.Self, count: map[string]int{}, ident: map[string]string{}}
	tp, err := h.media(at, func(e livekit.Event) {
		d.mediaEvent(e)
		r.event(e)
	})
	if err != nil {
		h.Abandon(at.SessionID, soranav1.SessionStateReason_SESSION_STATE_REASON_CALL_ENDED)
		return nil, fmt.Errorf("matrix call transport: %w", err)
	}
	sess, err := d.startSession(core.SessionConfig{
		ID:          at.SessionID,
		Participant: at.Caller,
		Language:    at.Language,
		Metadata:    at.Metadata,
		Transport:   tp,
	}, r)
	if err != nil {
		_ = tp.Close()
		h.Abandon(at.SessionID, soranav1.SessionStateReason_SESSION_STATE_REASON_CALL_ENDED)
		return nil, err
	}
	c := &matrixCall{d: d, id: at.SessionID, sess: sess, tp: tp, done: make(chan struct{})}
	go func() {
		_ = sess.Wait()
		close(c.done)
	}()
	return c, nil
}

// Abandon ends an accepted or dialled call whose Session never started.
func (h *matrixHost) Abandon(id string, reason soranav1.SessionStateReason) {
	h.dialled(id)
	h.d.postAgent(ending(id, reason))
}

// matrixCall is a running Matrix call's Session and transport.
type matrixCall struct {
	d    *Daemon
	id   string
	sess *session.Session
	tp   callMedia
	done chan struct{}
}

func (c *matrixCall) InstallLocalKey(index uint32, secret []byte) error {
	return c.tp.InstallLocalKey(index, secret)
}

func (c *matrixCall) ActivateLocalKey(index uint32) error { return c.tp.ActivateLocalKey(index) }

func (c *matrixCall) SetRemoteKey(identity string, index uint32, secret []byte) error {
	return c.tp.SetRemoteKey(identity, index, secret)
}

func (c *matrixCall) ForgetParticipant(identity string) { c.tp.ForgetParticipant(identity) }

func (c *matrixCall) KeyRejected(participant, device string, reason soranav1.MediaKeyRejectedReason) {
	c.d.postAgent(&soranav1.EngineMessage{SessionId: c.id, Payload: &soranav1.EngineMessage_MediaKeyRejected{
		MediaKeyRejected: &soranav1.MediaKeyRejected{Participant: participant, Device: device, Reason: reason},
	}})
}

func (c *matrixCall) End(reason soranav1.SessionStateReason) { c.sess.End(reason) }

func (c *matrixCall) Done() <-chan struct{} { return c.done }

// matrixRoster reports a Matrix call's participants to its Session as
// Matrix users: the LiveKit identities of one user's devices count as one
// participant, and the assistant's own devices as none.
type matrixRoster struct {
	user func(identity string) string
	self string

	mu      sync.Mutex
	sess    *session.Session
	pending []livekit.Event
	// count is the number of identities present per user; ident the user
	// each present identity counts for.
	count map[string]int
	ident map[string]string
}

func (r *matrixRoster) event(e livekit.Event) {
	if e.Kind != livekit.ParticipantJoined && e.Kind != livekit.ParticipantLeft {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sess == nil {
		r.pending = append(r.pending, e)
		return
	}
	r.apply(e)
}

func (r *matrixRoster) attach(sess *session.Session) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sess = sess
	for _, e := range r.pending {
		r.apply(e)
	}
	r.pending = nil
}

func (r *matrixRoster) apply(e livekit.Event) {
	if e.Kind == livekit.ParticipantLeft {
		u, ok := r.ident[e.Identity]
		if !ok {
			return
		}
		delete(r.ident, e.Identity)
		if r.count[u]--; r.count[u] == 0 {
			delete(r.count, u)
			r.sess.ParticipantLeft(u)
		}
		return
	}
	if _, ok := r.ident[e.Identity]; ok {
		return
	}
	u := r.user(e.Identity)
	if u == "" {
		u = e.Identity
	}
	if u == r.self {
		return
	}
	r.ident[e.Identity] = u
	if r.count[u]++; r.count[u] == 1 {
		r.sess.ParticipantJoined(u)
	}
}
