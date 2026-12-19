package daemon

import (
	"crypto/rand"
	"time"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/matrix"
)

// dialKeyTTL is how long a call.dial idempotency key is remembered.
const dialKeyTTL = 10 * time.Minute

// featureCallDial is announced when an Integration that dials is
// configured.
const featureCallDial = "call.dial"

// dialKey is an idempotency key; keys are per Principal.
type dialKey struct{ principal, key string }

// dialEntry is one call.dial and its result, shared by its duplicates.
type dialEntry struct {
	sessionID string
	expires   time.Time
	// res is set before done is closed.
	res  matrix.DialResult
	done chan struct{}
	// posted is closed once call.dial_result is queued to the Agent, so
	// the dialled Session's later messages follow it.
	posted chan struct{}
}

// features are the protocol feature flags this daemon announces.
func (d *Daemon) features() []string {
	if d.matrix == nil {
		return engineFeatures
	}
	return append(append([]string(nil), engineFeatures...), featureCallDial)
}

func dialResult(key, sessionID string, res matrix.DialResult) *soranav1.EngineMessage {
	return &soranav1.EngineMessage{SessionId: sessionID, Payload: &soranav1.EngineMessage_CallDialResult{
		CallDialResult: &soranav1.CallDialResult{IdempotencyKey: key, Outcome: res.Outcome, Message: res.Message},
	}}
}

// dial places the Agent's call.dial, answering it with call.dial_result.
// A key already used within dialKeyTTL gets the first dial's result and
// Session ID and places no call.
func (d *Daemon) dial(c *agentConn, m *soranav1.CallDial) {
	key := m.GetIdempotencyKey()
	switch {
	case key == "":
		c.post(dialResult(key, "", matrix.DialResult{
			Outcome: soranav1.CallDialOutcome_CALL_DIAL_OUTCOME_REFUSED, Message: "call.dial needs an idempotency_key",
		}))
		return
	case d.matrix == nil:
		c.post(dialResult(key, "", matrix.DialResult{
			Outcome: soranav1.CallDialOutcome_CALL_DIAL_OUTCOME_REFUSED, Message: "no Integration that dials is configured",
		}))
		return
	}
	h := d.matrix
	d.mu.Lock()
	k := dialKey{principal: d.agentName, key: key}
	d.mu.Unlock()
	now := d.clk.Now()
	h.mu.Lock()
	for dk, e := range h.dialKeys {
		if !now.Before(e.expires) {
			delete(h.dialKeys, dk)
		}
	}
	e, dup := h.dialKeys[k]
	if !dup {
		e = &dialEntry{sessionID: rand.Text(), expires: now.Add(dialKeyTTL), done: make(chan struct{}), posted: make(chan struct{})}
		h.dialKeys[k] = e
		h.dialing[e.sessionID] = e
	}
	h.mu.Unlock()
	go func() {
		if !dup {
			e.res = h.adapter.Dial(matrix.Dial{
				SessionID: e.sessionID, User: m.GetMatrixUser(), Room: m.GetMatrixRoom(), Language: m.GetLanguage(),
			})
			close(e.done)
		}
		<-e.done
		sid := ""
		if e.res.Outcome == soranav1.CallDialOutcome_CALL_DIAL_OUTCOME_RINGING {
			sid = e.sessionID
		}
		d.postAgent(dialResult(key, sid, e.res))
		if !dup {
			if sid == "" {
				h.mu.Lock()
				delete(h.dialing, e.sessionID)
				h.mu.Unlock()
			}
			close(e.posted)
		}
	}()
}

// dialled takes the ringing dial of Session id, if any, once its
// call.dial_result is queued: the dial ended or its Session starts.
func (h *matrixHost) dialled(id string) {
	h.mu.Lock()
	e := h.dialing[id]
	delete(h.dialing, id)
	h.mu.Unlock()
	if e != nil {
		<-e.posted
	}
}

// hangupDial cancels the ringing dial of Session id at the Agent's
// session.hangup; false if id names none.
func (h *matrixHost) hangupDial(id string) bool {
	h.mu.Lock()
	_, ok := h.dialing[id]
	h.mu.Unlock()
	if ok {
		h.adapter.CancelDial(id)
	}
	return ok
}
