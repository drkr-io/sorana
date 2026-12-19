package matrix_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync/atomic"
	"testing"

	"drkr.io/sorana/internal/matrix"
)

func newGuard(t *testing.T, c matrix.GuardConfig, dns map[string][]string) *matrix.Guard {
	t.Helper()
	g, err := matrix.NewGuard(c)
	if err != nil {
		t.Fatal(err)
	}
	matrix.SetResolver(g, func(_ context.Context, host string) ([]netip.Addr, error) {
		var out []netip.Addr
		for _, a := range dns[host] {
			out = append(out, netip.MustParseAddr(a))
		}
		return out, nil
	})
	return g
}

func TestGuardCheck(t *testing.T) {
	dns := map[string][]string{
		"sfu.example.org":    {"93.184.216.34"},
		"mixed.example.org":  {"93.184.216.34", "10.0.0.7"},
		"lan.example.org":    {"192.168.1.20"},
		"v6.example.org":     {"2606:4700::1111"},
		"nat64.example.org":  {"64:ff9b::a00:1"},
		"sixto4.example.org": {"2002:7f00:1::1"},
		"meta.example.org":   {"169.254.169.254"},
		"cgnat.example.org":  {"100.64.1.1"},
	}
	open := newGuard(t, matrix.GuardConfig{}, dns)
	listed := newGuard(t, matrix.GuardConfig{
		Domains: []string{"sfu.example.org", "*.calls.example.net"}, PrivateNetworks: []string{"192.168.1.0/24"},
	}, map[string][]string{
		"sfu.example.org":        {"93.184.216.34"},
		"eu.calls.example.net":   {"192.168.1.30"},
		"calls.example.net":      {"93.184.216.34"},
		"other.example.org":      {"93.184.216.34"},
		"sfu.example.org.evil.x": {"93.184.216.34"},
	})
	for _, tc := range []struct {
		name  string
		g     *matrix.Guard
		url   string
		allow bool
	}{
		{"public https", open, "https://sfu.example.org/livekit/jwt", true},
		{"public wss", open, "wss://sfu.example.org", true},
		{"public v6", open, "wss://v6.example.org", true},
		{"public literal", open, "https://93.184.216.34/", true},
		{"plain http", open, "http://sfu.example.org", false},
		{"plain ws", open, "ws://sfu.example.org", false},
		{"user info", open, "https://user:pw@sfu.example.org", false},
		{"one private address", open, "https://mixed.example.org", false},
		{"private network", open, "https://lan.example.org", false},
		{"loopback literal", open, "https://127.0.0.1:8443", false},
		{"v6 loopback", open, "https://[::1]/", false},
		{"v4-mapped loopback", open, "https://[::ffff:127.0.0.1]/", false},
		{"metadata service", open, "https://meta.example.org", false},
		{"carrier-grade NAT", open, "https://cgnat.example.org", false},
		{"NAT64 of a private address", open, "https://nat64.example.org", false},
		{"6to4 of loopback", open, "https://sixto4.example.org", false},
		{"unresolvable", open, "https://nowhere.example.org", false},
		{"listed domain", listed, "wss://sfu.example.org", true},
		{"listed wildcard on allowed private network", listed, "wss://eu.calls.example.net", true},
		{"wildcard does not cover its apex", listed, "wss://calls.example.net", false},
		{"unlisted domain", listed, "wss://other.example.org", false},
		{"listed domain as a prefix", listed, "wss://sfu.example.org.evil.x", false},
		{"listed private network literal", listed, "https://192.168.1.9", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tc.g.Check(context.Background(), tc.url)
			if tc.allow && err != nil {
				t.Fatalf("Check(%s) = %v, want allowed", tc.url, err)
			}
			if !tc.allow && !errors.Is(err, matrix.ErrBlockedURL) {
				t.Fatalf("Check(%s) = %v, want ErrBlockedURL", tc.url, err)
			}
		})
	}
}

// The guard's client refuses to connect to a blocked address, so a host
// that resolved to a public address at Check time cannot be rebound to a
// private one, and refuses redirects to plain HTTP.
func TestGuardClientBlocksAtDial(t *testing.T) {
	var hit atomic.Bool
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hit.Store(true) }))
	defer srv.Close()
	g := newGuard(t, matrix.GuardConfig{}, nil)
	resp, err := g.Client().Get(srv.URL)
	if err == nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, matrix.ErrBlockedURL) || hit.Load() {
		t.Fatalf("GET loopback = %v (reached: %v), want ErrBlockedURL", err, hit.Load())
	}

	redirect := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			http.Redirect(w, r, "http://127.0.0.1:1/next", http.StatusFound)
		}
	}))
	defer redirect.Close()
	pool := redirect.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	g2 := newGuard(t, matrix.GuardConfig{PrivateNetworks: []string{"127.0.0.0/8"}, RootCAs: pool}, nil)
	resp, err = g2.Client().Get(redirect.URL + "/start")
	if err == nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, matrix.ErrBlockedURL) {
		t.Fatalf("redirect to http = %v, want ErrBlockedURL", err)
	}
}

func TestIdentityVector(t *testing.T) {
	// The js-sdk's computeLivekitParticipantIdentity for user and member.
	if got := matrix.HashIdentity("@alice:example.com", "memberABC"); got != "M3VnsLXrkbxIDINXO64u8PZzFyD9ZYFiQULR2dshWYs" {
		t.Fatalf("identity = %s", got)
	}
}
