package daemon

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/inbox"
)

// collect serves c's send queue into a channel until the test ends.
func collect(t *testing.T, c *agentConn) <-chan *soranav1.EngineMessage {
	ch := make(chan *soranav1.EngineMessage, 16)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.out.Serve(ctx, func(o outbound) { ch <- o.m })
	}()
	t.Cleanup(func() { cancel(); <-done })
	return ch
}

func nextHealth(t *testing.T, ch <-chan *soranav1.EngineMessage) *soranav1.EngineHealth {
	t.Helper()
	select {
	case m := <-ch:
		return m.GetEngineHealth()
	case <-time.After(5 * time.Second):
		t.Fatal("no engine_health")
		return nil
	}
}

// A Matrix sync outage reaches the Agent as one failing event however
// often the sync is retried, then one healthy event once it recovers; an
// Agent connecting during the outage learns of it after HelloAck.
func TestMatrixSyncHealth(t *testing.T) {
	h := newHealthHook()
	d := &Daemon{log: slog.New(slog.DiscardHandler), health: h}
	h.d.Store(d)
	c := &agentConn{out: inbox.New[outbound](nil)}
	d.agent = c
	got := collect(t, c)

	h.matrixSync(errors.New("connection refused"))
	h.matrixSync(errors.New("connection refused"))
	if e := nextHealth(t, got); e.GetComponent() != soranav1.HealthComponent_HEALTH_COMPONENT_MATRIX ||
		e.GetState() != soranav1.HealthState_HEALTH_STATE_FAILING {
		t.Fatalf("first event %v, want matrix failing", e)
	}

	late := &agentConn{out: inbox.New[outbound](nil)}
	h.replay(late)
	if e := nextHealth(t, collect(t, late)); e.GetState() != soranav1.HealthState_HEALTH_STATE_FAILING {
		t.Fatalf("replayed %v, want matrix failing", e)
	}

	h.matrixSync(nil)
	if e := nextHealth(t, got); e.GetComponent() != soranav1.HealthComponent_HEALTH_COMPONENT_MATRIX ||
		e.GetState() != soranav1.HealthState_HEALTH_STATE_HEALTHY {
		t.Fatalf("second event %v, want matrix healthy: the repeated failure was reported again", e)
	}
	h.matrixSync(nil)
	select {
	case m := <-got:
		t.Fatalf("unexpected %v after recovery", m)
	case <-time.After(50 * time.Millisecond):
	}
}
