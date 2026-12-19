package matrix

import (
	"context"
	"net/netip"
)

// Flush returns once the adapter's loop has run everything posted before.
func (a *Adapter) Flush() {
	done := make(chan struct{})
	a.post(func() { close(done) })
	<-done
}

// SetResolver replaces the guard's DNS lookups.
func SetResolver(g *Guard, f func(ctx context.Context, host string) ([]netip.Addr, error)) {
	g.resolve = f
}

// HashIdentity is the MatrixRTC LiveKit identity of a member.
var HashIdentity = hashIdentity
