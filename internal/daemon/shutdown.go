package daemon

import (
	"context"
	"maps"
	"slices"

	"drkr.io/sorana/internal/inbox"
)

// shutdown ends the daemon in order, within the configured
// sessions.shutdown deadline: no Session starts and no ring is sent
// after it begins; every Session cancels its Responses with their
// Delivery reports, says goodbye and reports ending with reason shutdown;
// the Matrix adapter leaves each call as its Session ends and the rest as
// it stops; then the Agent's send queue drains. Once the deadline passes,
// stopBase cuts whatever still runs. base is the Serve context.
func (d *Daemon) shutdown(base context.Context, stopBase, stopMatrix context.CancelFunc, matrixDone <-chan struct{}) {
	deadline := d.cfg.Sessions.Shutdown
	cut := d.clk.AfterFunc(deadline, stopBase)
	defer cut.Stop()

	d.mu.Lock()
	d.closed = true
	sessions := slices.Collect(maps.Values(d.sessions))
	d.mu.Unlock()
	d.log.Info("shutting down: new sessions are refused", "sessions", len(sessions), "deadline", deadline)
	for _, s := range sessions {
		s.Shutdown()
	}
	ended := make(chan struct{})
	go func() {
		d.sessWG.Wait()
		close(ended)
	}()
	if !await(base, ended) {
		d.log.Warn("shutdown deadline passed: cutting the remaining sessions")
	}
	stopMatrix()
	if !await(base, matrixDone) {
		d.log.Warn("shutdown deadline passed: matrix calls may not have been left")
	}

	d.mu.Lock()
	a := d.agent
	d.mu.Unlock()
	if a == nil {
		return
	}
	flushed := make(chan struct{})
	a.out.Post(inbox.Normal, outbound{flushed: flushed})
	if !await(base, flushed) {
		d.log.Warn("shutdown deadline passed: the Agent may have missed the last messages")
	}
}

// await waits for done; false if base ended first.
func await(base context.Context, done <-chan struct{}) bool {
	select {
	case <-done:
		return true
	case <-base.Done():
		return false
	}
}
