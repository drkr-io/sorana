package matrix

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
)

// ErrBlockedURL is returned for a URL the Guard does not allow.
var ErrBlockedURL = errors.New("blocked outbound URL")

// Guard checks URLs that come from untrusted sources, such as the SFUs
// and token services remote call members name, before Sorana connects to
// them: they must be https or wss, their host must be in the domain
// allow-list if there is one, and every address the host resolves to must
// be public unless it is in an allowed private network.
type Guard struct {
	domains []string
	allowed []netip.Prefix
	resolve func(ctx context.Context, host string) ([]netip.Addr, error)
	client  *http.Client
}

// GuardConfig configures a Guard.
type GuardConfig struct {
	// Domains, if set, are the only hosts allowed: "example.org" allows
	// that host, "*.example.org" its subdomains.
	Domains []string
	// PrivateNetworks are CIDR prefixes allowed although not public.
	PrivateNetworks []string
	// RootCAs, if set, replaces the system roots for the Guard's HTTP
	// client; tests use it.
	RootCAs *x509.CertPool
}

// NewGuard builds a Guard.
func NewGuard(c GuardConfig) (*Guard, error) {
	g := &Guard{resolve: func(ctx context.Context, host string) ([]netip.Addr, error) {
		return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	}}
	for _, d := range c.Domains {
		g.domains = append(g.domains, strings.TrimSuffix(strings.ToLower(d), "."))
	}
	for _, n := range c.PrivateNetworks {
		p, err := netip.ParsePrefix(n)
		if err != nil {
			return nil, fmt.Errorf("url guard: %w", err)
		}
		g.allowed = append(g.allowed, p.Masked())
	}
	d := &net.Dialer{
		Timeout: 10 * time.Second,
		// The address is checked again at connect time, after DNS, so a
		// host that resolves differently on the second lookup cannot
		// reach a blocked address.
		Control: func(_, address string, _ syscall.RawConn) error {
			ap, err := netip.ParseAddrPort(address)
			if err != nil {
				return fmt.Errorf("%w: %v", ErrBlockedURL, err)
			}
			if !g.addrAllowed(ap.Addr()) {
				return fmt.Errorf("%w: %s is not a public address", ErrBlockedURL, ap.Addr())
			}
			return nil
		},
	}
	g.client = &http.Client{
		Timeout: 15 * time.Second,
		Transport: &http.Transport{
			// No proxy: the dial check must see the real destination.
			Proxy:               nil,
			DialContext:         d.DialContext,
			TLSClientConfig:     &tls.Config{RootCAs: c.RootCAs, MinVersion: tls.VersionTLS12},
			TLSHandshakeTimeout: 10 * time.Second,
			ForceAttemptHTTP2:   true,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			return g.checkStatic(req.URL)
		},
	}
	return g, nil
}

// Client is an HTTP client for guarded URLs: every connection, including
// redirects, goes only to allowed addresses. Check each URL first.
func (g *Guard) Client() *http.Client { return g.client }

// Check parses raw and allows it only if it is https or wss, its host is
// allowed and every address it resolves to is allowed.
func (g *Guard) Check(ctx context.Context, raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: not a URL", ErrBlockedURL)
	}
	if err := g.checkStatic(u); err != nil {
		return nil, err
	}
	host := u.Hostname()
	if a, err := netip.ParseAddr(host); err == nil {
		if !g.addrAllowed(a) {
			return nil, fmt.Errorf("%w: %s is not a public address", ErrBlockedURL, a)
		}
		return u, nil
	}
	addrs, err := g.resolve(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("%w: resolving %s: %v", ErrBlockedURL, host, err)
	}
	if len(addrs) == 0 {
		return nil, fmt.Errorf("%w: %s has no address", ErrBlockedURL, host)
	}
	for _, a := range addrs {
		if !g.addrAllowed(a) {
			return nil, fmt.Errorf("%w: %s resolves to %s, which is not a public address", ErrBlockedURL, host, a)
		}
	}
	return u, nil
}

// checkStatic checks what needs no DNS: scheme, user info and domain.
func (g *Guard) checkStatic(u *url.URL) error {
	if u.Scheme != "https" && u.Scheme != "wss" {
		return fmt.Errorf("%w: scheme %q is not https or wss", ErrBlockedURL, u.Scheme)
	}
	if u.User != nil {
		return fmt.Errorf("%w: user info in URL", ErrBlockedURL)
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" {
		return fmt.Errorf("%w: no host", ErrBlockedURL)
	}
	if len(g.domains) == 0 {
		return nil
	}
	for _, d := range g.domains {
		if sub, ok := strings.CutPrefix(d, "*."); ok {
			if strings.HasSuffix(host, "."+sub) {
				return nil
			}
		} else if host == d {
			return nil
		}
	}
	return fmt.Errorf("%w: host %s is not in the domain allow-list", ErrBlockedURL, host)
}

// addrAllowed reports whether a is public or in an allowed network.
func (g *Guard) addrAllowed(a netip.Addr) bool {
	a = a.Unmap().WithZone("")
	for _, p := range g.allowed {
		if p.Contains(a) {
			return true
		}
	}
	return public(a)
}

// nonPublic are special-purpose ranges netip has no predicate for.
var nonPublic = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("fec0::/10"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
}

// Ranges that embed an IPv4 address, which must itself be public.
var (
	nat64     = netip.MustParsePrefix("64:ff9b::/96")
	sixToFour = netip.MustParsePrefix("2002::/16")
)

// public reports whether a is a globally routable unicast address.
func public(a netip.Addr) bool {
	if !a.IsValid() || a.IsUnspecified() || a.IsLoopback() || a.IsPrivate() ||
		a.IsLinkLocalUnicast() || a.IsLinkLocalMulticast() || a.IsInterfaceLocalMulticast() || a.IsMulticast() {
		return false
	}
	for _, p := range nonPublic {
		if p.Contains(a) {
			return false
		}
	}
	if a.Is6() {
		b := a.As16()
		switch {
		case nat64.Contains(a):
			return public(netip.AddrFrom4([4]byte(b[12:16])))
		case sixToFour.Contains(a):
			return public(netip.AddrFrom4([4]byte(b[2:6])))
		}
	}
	return true
}
