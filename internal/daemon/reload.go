package daemon

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"slices"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"drkr.io/sorana/internal/auth"
	"drkr.io/sorana/internal/config"
)

// identities maps cfg's Principals to caller identities and loads the
// remote listener's TLS material.
func identities(cfg *config.Config) (auth.Identities, error) {
	ids := auth.Identities{UIDs: map[uint32]auth.Principal{}, URISANs: map[string]auth.Principal{}}
	for _, p := range cfg.Principals {
		ap := auth.Principal{Name: p.Name, Scopes: slices.Clone(p.Scopes)}
		if p.UnixUID != nil {
			ids.UIDs[*p.UnixUID] = ap
		} else {
			ids.URISANs[p.MTLSURISAN] = ap
		}
	}
	if r := cfg.Remote; r != nil {
		m, err := auth.LoadTLS(r.TLS.CertFile, r.TLS.KeyFile, r.TLS.ClientCAFile)
		if err != nil {
			return auth.Identities{}, fmt.Errorf("daemon: remote.tls: %w", err)
		}
		ids.TLS = m
	}
	return ids, nil
}

// Reload applies a new validated config's Principals, Agent and TLS
// certificates. Streams of Principals that were removed, whose identity
// changed or that lost the stream's scope are closed; if the Agent
// changed, the old Agent's stream is closed. A changed listener (socket
// path or group, remote address) needs a restart and fails the Reload.
// Other settings keep their values until a restart. A failed Reload
// changes nothing.
func (d *Daemon) Reload(cfg *config.Config) error {
	d.reloadMu.Lock()
	defer d.reloadMu.Unlock()
	if err := listenersChanged(d.cfg, cfg); err != nil {
		return err
	}
	ids, err := identities(cfg)
	if err != nil {
		return err
	}
	// Revoking first gives a removed Agent's stream the revocation status.
	d.dir.Set(ids)
	d.mu.Lock()
	old := d.agentName
	d.agentName = cfg.Agent
	c := d.agent
	d.mu.Unlock()
	if c != nil && old != cfg.Agent {
		c.cancel(notServedAgent(cfg.Agent, old))
	}
	return nil
}

// listenersChanged reports listener settings that differ between the
// running config and next.
func listenersChanged(running, next *config.Config) error {
	var changed []string
	if running.Socket != next.Socket {
		changed = append(changed, "socket")
	}
	switch r, n := running.Remote, next.Remote; {
	case (r == nil) != (n == nil):
		changed = append(changed, "remote")
	case r != nil && r.Address != n.Address:
		changed = append(changed, "remote.address")
	}
	if len(changed) > 0 {
		return fmt.Errorf("daemon: reload: %v changed; restart the daemon to apply it", changed)
	}
	return nil
}

// servesAgent refuses a Principal other than the served Agent.
func (d *Daemon) servesAgent(name string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if name != d.agentName {
		return notServedAgent(d.agentName, name)
	}
	return nil
}

func notServedAgent(agent, name string) error {
	return status.Errorf(codes.PermissionDenied, "this daemon serves the Agent %q, not %q", agent, name)
}

// watchReload calls Options.Reload and Reload on each SIGHUP until stop
// is called. Without Options.Reload, or on a platform without SIGHUP, it
// does nothing.
func (d *Daemon) watchReload(ctx context.Context) (stop func()) {
	if d.reload == nil || reloadSignal == nil {
		return func() {}
	}
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, reloadSignal)
	quit, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-ctx.Done():
				return
			case <-quit:
				return
			case <-hup:
				d.reloadNow()
			}
		}
	}()
	return func() {
		signal.Stop(hup)
		close(quit)
		<-done
	}
}

func (d *Daemon) reloadNow() {
	cfg, err := d.reload()
	if err == nil {
		err = d.Reload(cfg)
	}
	if err != nil {
		d.log.Error("reload failed; keeping the running config", "err", err)
		return
	}
	d.log.Info("reloaded principals and certificates", "agent", cfg.Agent, "principals", len(cfg.Principals))
}
