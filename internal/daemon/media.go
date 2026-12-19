package daemon

import (
	"context"
	"errors"
	"sync"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/calltransport"
	"drkr.io/sorana/internal/session"
	"drkr.io/sorana/internal/transport/livekit"
	"drkr.io/sorana/transport"
)

// mediaTransports maps Session IDs to their transports, for UpdateKeys.
type mediaTransports struct {
	mu   sync.Mutex
	byID map[string]transport.Transport
}

func (m *mediaTransports) get(id string) transport.Transport {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.byID[id]
}

func (m *mediaTransports) set(id string, tp transport.Transport) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if tp == nil {
		delete(m.byID, id)
		return
	}
	if m.byID == nil {
		m.byID = map[string]transport.Transport{}
	}
	m.byID[id] = tp
}

// roster forwards a transport's participant events to its Session. The
// transport may report participants before the Session exists; they wait
// for attach, in order.
type roster struct {
	mu      sync.Mutex
	sess    *session.Session
	pending []livekit.Event
}

func (r *roster) event(e livekit.Event) {
	if e.Kind != livekit.ParticipantJoined && e.Kind != livekit.ParticipantLeft {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sess == nil {
		r.pending = append(r.pending, e)
		return
	}
	forward(r.sess, e)
}

// attach starts forwarding to sess.
func (r *roster) attach(sess *session.Session) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sess = sess
	for _, e := range r.pending {
		forward(sess, e)
	}
	r.pending = nil
}

// forward reports e to sess; Session methods never block.
func forward(sess *session.Session, e livekit.Event) {
	if e.Kind == livekit.ParticipantJoined {
		sess.ParticipantJoined(e.Identity)
	} else {
		sess.ParticipantLeft(e.Identity)
	}
}

// livekitTransport builds the LiveKit transport for a validated Join
// descriptor; participant events go to r.
func (d *Daemon) livekitTransport(jd *soranav1.JoinDescriptor, r *roster) (transport.Transport, error) {
	eps := make([]livekit.Endpoint, len(jd.GetEndpoints()))
	for i, ep := range jd.GetEndpoints() {
		eps[i] = livekit.Endpoint{URL: ep.GetUrl(), Token: ep.GetCredentials(), Purpose: livekit.Subscribe}
		if ep.GetPurpose() == soranav1.EndpointPurpose_ENDPOINT_PURPOSE_PUBLISH {
			eps[i].Purpose = livekit.Publish
		}
	}
	tp, err := livekit.New(livekit.Config{
		Endpoints: eps,
		Encrypted: jd.GetEncryptionMode() == soranav1.EncryptionMode_ENCRYPTION_MODE_GCM,
		Keys:      mediaKeys(jd.GetKeys()),
		Clock:     d.clk,
		OnEvent: func(e livekit.Event) {
			d.mediaEvent(e)
			r.event(e)
		},
		Log: d.log,
	})
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	return tp, nil
}

// mediaEvent logs a transport event. Identities stay out of logs.
func (d *Daemon) mediaEvent(e livekit.Event) {
	switch e.Kind {
	case livekit.KeyMissing:
		d.log.Warn("media key missing; that audio is silent", "index", e.Index)
	case livekit.KeyRestored:
		d.log.Info("media key restored", "index", e.Index)
	case livekit.EncryptionMismatch:
		d.log.Warn("a participant's track does not match the call's encryption; it is not played")
	}
}

func mediaKeys(keys []*soranav1.MediaKey) []calltransport.Key {
	out := make([]calltransport.Key, len(keys))
	for i, k := range keys {
		out[i] = calltransport.Key{Identity: k.GetParticipantIdentity(), Index: k.GetIndex(), Secret: k.GetKey()}
	}
	return out
}

// watchTransport registers a Session's transport for UpdateKeys and, for a
// transport that can lose the call on its own, ends the Session with
// reason media_lost when it does, so the Agent learns of it on its
// stream. The returned func unregisters and closes the transport; call it
// once the Session has ended.
func (d *Daemon) watchTransport(id string, sess *session.Session, tp transport.Transport) func() {
	d.media.set(id, tp)
	c, ok := tp.(calltransport.Connected)
	if !ok {
		return func() { d.media.set(id, nil) }
	}
	stop := make(chan struct{})
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		select {
		case <-c.Done():
			if err := c.Err(); err != nil {
				d.log.Warn("session media lost; ending the session", "session", id, "err", err)
				sess.End(soranav1.SessionStateReason_SESSION_STATE_REASON_MEDIA_LOST)
			}
		case <-stop:
		}
	}()
	return func() {
		d.media.set(id, nil)
		close(stop)
		<-watched
		_ = c.Close()
	}
}

// UpdateKeys replaces an attached Session's media keys.
func (s callControlService) UpdateKeys(_ context.Context, req *soranav1.UpdateKeysRequest) (*soranav1.UpdateKeysResponse, error) {
	d := s.d
	id := req.GetSessionId()
	d.mu.Lock()
	live := d.sessions[id] != nil
	d.mu.Unlock()
	tp := d.media.get(id)
	if !live || tp == nil {
		return nil, status.Errorf(codes.NotFound, "no session %q", id)
	}
	k, ok := tp.(calltransport.Keyed)
	if !ok {
		return nil, status.Error(codes.FailedPrecondition, "the session's transport has no media keys")
	}
	if err := k.UpdateKeys(mediaKeys(req.GetKeys())); err != nil {
		if errors.Is(err, livekit.ErrNotEncrypted) {
			return nil, status.Error(codes.FailedPrecondition, err.Error())
		}
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	return &soranav1.UpdateKeysResponse{}, nil
}
