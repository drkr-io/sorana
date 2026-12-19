package daemon

import (
	"log/slog"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"drkr.io/sorana/internal/core"
	"drkr.io/sorana/internal/session"
)

// participants receives a Session once it runs, to report the
// transport's participants to it.
type participants interface {
	attach(sess *session.Session)
}

// startSession starts the Session sc within the Session cap: its messages
// go to the connected Agent, its transport is watched, and it is removed
// once it ends. The error is a gRPC status.
func (d *Daemon) startSession(sc core.SessionConfig, r participants) (*session.Session, error) {
	d.mu.Lock()
	switch {
	case d.closed:
		d.mu.Unlock()
		return nil, status.Error(codes.Unavailable, errShutdown.Error())
	case d.agent == nil:
		d.mu.Unlock()
		return nil, status.Error(codes.FailedPrecondition, "no Agent is connected")
	case len(d.sessions)+d.starting >= d.cfg.Sessions.Max:
		d.mu.Unlock()
		d.rejected.Add(1)
		d.tel.SessionRejected()
		return nil, status.Errorf(codes.ResourceExhausted, "session cap of %d reached", d.cfg.Sessions.Max)
	}
	d.starting++
	d.sessWG.Add(1)
	base := d.base
	id := sc.ID
	sc.Drafts = d.agent.drafts
	l := newLink(id, d.cfg.Sessions.Replay, d.edge, d.agent)
	d.links[id] = l
	d.mu.Unlock()

	sc.Agent = l.emit
	if sc.Trace == nil && d.log.Enabled(base, slog.LevelDebug) {
		sc.Trace = func(line string) { d.log.Debug("session decision", "session", id, "decision", line) }
	}
	sess, err := d.eng.NewSession(base, sc)
	d.mu.Lock()
	d.starting--
	// The daemon began shutting down while the Session started.
	closing := d.closed
	if err == nil {
		d.sessions[id] = sess
		l.bind(sess)
	} else {
		delete(d.links, id)
	}
	d.mu.Unlock()
	if err != nil {
		d.sessWG.Done()
		d.log.Error("session start failed", "err", err)
		return nil, status.Error(codes.Internal, "session start failed")
	}
	r.attach(sess)
	d.log.Info("session attached", "session", id)
	if closing {
		sess.Shutdown()
	}

	unwatch := d.watchTransport(id, sess, sc.Transport)
	go func() {
		defer d.sessWG.Done()
		err := sess.Wait()
		unwatch()
		d.mu.Lock()
		if d.sessions[id] == sess {
			delete(d.sessions, id)
		}
		delete(d.links, id)
		d.mu.Unlock()
		if err != nil {
			d.log.Error("session failed", "session", id, "err", err)
		}
	}()
	return sess, nil
}
