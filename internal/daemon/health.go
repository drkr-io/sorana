package daemon

import (
	"strings"
	"sync"
	"sync/atomic"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/inference"
	"drkr.io/sorana/internal/provider/perr"
	"drkr.io/sorana/internal/provider/policy"
	"drkr.io/sorana/internal/session"
)

// healthHook tracks daemon-wide health and reports it to the connected
// Agent with an empty session_id, and in logs: provider.health when the
// reliability policy marks a provider exhausted or healthy, engine_health
// when local inference runs degraded or the Matrix sync fails or
// recovers. Each Agent connection also gets the current unhealthy states
// right after HelloAck. Changes before the Daemon exists, or with no
// Agent connected, are only kept.
type healthHook struct {
	d atomic.Pointer[Daemon]

	mu sync.Mutex
	// exhausted holds the providers in cooldown, by kind and name.
	exhausted map[providerKey]*soranav1.ProviderHealth
	// unhealthy holds the components that are not healthy.
	unhealthy map[soranav1.HealthComponent]*soranav1.EngineHealth
}

type providerKey struct {
	kind soranav1.ProviderKind
	name string
}

func newHealthHook() *healthHook {
	return &healthHook{
		exhausted: map[providerKey]*soranav1.ProviderHealth{},
		unhealthy: map[soranav1.HealthComponent]*soranav1.EngineHealth{},
	}
}

// post reports a provider's health change from the policy Monitor.
func (h *healthHook) post(e policy.Health) {
	m := &soranav1.ProviderHealth{
		Provider: e.Provider,
		State:    soranav1.ProviderHealthState_PROVIDER_HEALTH_STATE_HEALTHY,
	}
	switch e.Kind {
	case perr.ASR:
		m.Kind = soranav1.ProviderKind_PROVIDER_KIND_ASR
	case perr.TTS:
		m.Kind = soranav1.ProviderKind_PROVIDER_KIND_TTS
	}
	if e.Exhausted {
		m.State = soranav1.ProviderHealthState_PROVIDER_HEALTH_STATE_EXHAUSTED
		m.CooldownMs = uint64(e.Cooldown.Milliseconds())
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	key := providerKey{m.Kind, m.Provider}
	if e.Exhausted {
		h.exhausted[key] = m
	} else {
		delete(h.exhausted, key)
	}
	d := h.d.Load()
	if d == nil {
		return
	}
	if e.Exhausted {
		d.log.Warn("provider exhausted", "kind", e.Kind.String(), "provider", e.Provider, "cooldown_ms", e.Cooldown.Milliseconds())
	} else {
		d.log.Info("provider healthy", "kind", e.Kind.String(), "provider", e.Provider)
	}
	d.postAgent(&soranav1.EngineMessage{Payload: &soranav1.EngineMessage_ProviderHealth{ProviderHealth: m}})
}

// set records component's state and reports a change; detail is fixed
// operator-facing text. It reports whether the state changed.
func (h *healthHook) set(component soranav1.HealthComponent, state soranav1.HealthState, detail string) bool {
	m := &soranav1.EngineHealth{Component: component, State: state, Detail: detail}
	h.mu.Lock()
	defer h.mu.Unlock()
	old, was := h.unhealthy[component]
	if state == soranav1.HealthState_HEALTH_STATE_HEALTHY {
		if !was {
			return false
		}
		delete(h.unhealthy, component)
	} else {
		if was && old.GetState() == state && old.GetDetail() == detail {
			return false
		}
		h.unhealthy[component] = m
	}
	if d := h.d.Load(); d != nil {
		d.postAgent(&soranav1.EngineMessage{Payload: &soranav1.EngineMessage_EngineHealth{EngineHealth: m}})
	}
	return true
}

// replay sends c the current unhealthy states; call it once c is the
// Daemon's Agent connection, so no change is missed.
func (h *healthHook) replay(c *agentConn) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, m := range h.unhealthy {
		c.post(&soranav1.EngineMessage{Payload: &soranav1.EngineMessage_EngineHealth{EngineHealth: m}})
	}
	for _, m := range h.exhausted {
		c.post(&soranav1.EngineMessage{Payload: &soranav1.EngineMessage_ProviderHealth{ProviderHealth: m}})
	}
}

// inference records the local inference state; degraded mode is already
// logged by inference.Build.
func (h *healthHook) inference(s session.Inference) {
	if !s.Degraded {
		return
	}
	var why []string
	switch s.VAD {
	case inference.VADEnergy:
		why = append(why, "voice activity is detected by frame energy")
	case inference.VADSileroGo:
		why = append(why, "ONNX Runtime is unavailable: voice activity runs on pure-Go Silero")
	}
	if !s.TurnDetection {
		why = append(why, "no turn detector: Turns commit on silence and the provider's endpointing hint")
	}
	h.set(soranav1.HealthComponent_HEALTH_COMPONENT_LOCAL_INFERENCE, soranav1.HealthState_HEALTH_STATE_DEGRADED, strings.Join(why, "; "))
}

// matrixSync records the Matrix adapter's sync result: err is a failed
// /sync, which the adapter retries; nil is the first success after one.
func (h *healthHook) matrixSync(err error) {
	if err == nil {
		if h.set(soranav1.HealthComponent_HEALTH_COMPONENT_MATRIX, soranav1.HealthState_HEALTH_STATE_HEALTHY, "") {
			if d := h.d.Load(); d != nil {
				d.log.Info("matrix sync recovered")
			}
		}
		return
	}
	changed := h.set(soranav1.HealthComponent_HEALTH_COMPONENT_MATRIX, soranav1.HealthState_HEALTH_STATE_FAILING,
		"the Matrix sync with the homeserver fails: incoming Matrix calls are not answered")
	if d := h.d.Load(); d != nil {
		if changed {
			d.log.Warn("matrix sync failing; retrying", "err", err)
		} else {
			d.log.Debug("matrix sync still failing", "err", err)
		}
	}
}
