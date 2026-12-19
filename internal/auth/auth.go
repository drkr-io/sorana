// Package auth authenticates gRPC callers as Principals and checks their
// scopes. On the Unix socket a caller is its peer UID, read from the
// kernel; on the remote listener it is the URI SAN of a client
// certificate issued by the operator CA, over TLS 1.3 only.
package auth

import (
	"context"
	"slices"
	"strings"
	"sync"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

// Principal is an authenticated caller and its scopes.
type Principal struct {
	Name   string
	Scopes []string
}

// Has reports whether p holds scope.
func (p Principal) Has(scope string) bool { return slices.Contains(p.Scopes, scope) }

type principalKey struct{}

// FromContext returns the Principal an interceptor of a Directory
// authenticated.
func FromContext(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(principalKey{}).(Principal)
	return p, ok
}

// Identities maps caller identities to Principals.
type Identities struct {
	// UIDs maps Unix peer UIDs.
	UIDs map[uint32]Principal
	// URISANs maps client certificate URI SANs, matched exactly.
	URISANs map[string]Principal
	// TLS verifies remote callers. Nil refuses every TCP connection.
	TLS *TLSMaterial
}

// Directory maps caller identities to Principals and gates each gRPC
// service on a scope. Set replaces its Identities and closes the streams
// they no longer authorize.
type Directory struct {
	// scopes maps a full service name to the scope it requires.
	scopes map[string]string
	tls    credentials.TransportCredentials

	mu      sync.Mutex
	ids     Identities
	streams map[*liveStream]struct{}
}

// liveStream is a streaming call an interceptor authorized.
type liveStream struct {
	info   credentials.AuthInfo
	name   string
	scope  string
	cancel context.CancelCauseFunc
	// revoked is the status the stream ended with once Set revoked it.
	revoked error
}

// NewDirectory returns a Directory with no Identities whose services
// require the given scopes, keyed by full service name such as
// "sorana.v1.Agent". Services not listed are refused.
func NewDirectory(scopes map[string]string) *Directory {
	d := &Directory{scopes: scopes, streams: map[*liveStream]struct{}{}}
	d.tls = newTLSCredentials(d.tlsConfig)
	return d
}

// Set replaces the Directory's Identities. Every open stream is checked
// again: a stream whose caller no longer maps to the same Principal, or
// whose Principal lost the stream's scope, is closed with Unauthenticated
// or PermissionDenied.
func (d *Directory) Set(ids Identities) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.ids = ids
	for s := range d.streams {
		if s.revoked != nil {
			continue
		}
		var err error
		switch p, idErr := d.identify(s.info); {
		case idErr != nil:
			err = status.Errorf(codes.Unauthenticated, "Principal %q is no longer authorized", s.name)
		case p.Name != s.name:
			err = status.Errorf(codes.Unauthenticated, "credentials of Principal %q now map to %q", s.name, p.Name)
		case !p.Has(s.scope):
			err = status.Errorf(codes.PermissionDenied, "Principal %q lost the %s scope", s.name, s.scope)
		}
		if err != nil {
			s.revoked = err
			s.cancel(err)
		}
	}
}

// identify maps a connection's credentials to a Principal. d.mu is held.
func (d *Directory) identify(info credentials.AuthInfo) (Principal, error) {
	switch info := info.(type) {
	case PeerInfo:
		p, ok := d.ids.UIDs[info.UID]
		if !ok {
			return Principal{}, status.Errorf(codes.Unauthenticated, "peer UID %d is not a configured Principal", info.UID)
		}
		return p, nil
	case credentials.TLSInfo:
		return d.identifyCert(info)
	default:
		return Principal{}, status.Error(codes.Unauthenticated, "unsupported caller credentials")
	}
}

// identifyCert verifies a client certificate against the current operator
// CA, so a connection made before a CA change is judged by the new one,
// and maps its one matching URI SAN to a Principal.
func (d *Directory) identifyCert(info credentials.TLSInfo) (Principal, error) {
	chain := info.State.PeerCertificates
	if d.ids.TLS == nil || len(chain) == 0 {
		return Principal{}, status.Error(codes.Unauthenticated, "remote callers are not accepted")
	}
	if err := d.ids.TLS.verify(chain); err != nil {
		return Principal{}, status.Error(codes.Unauthenticated, "client certificate is not trusted by the operator CA")
	}
	var found *Principal
	for _, u := range chain[0].URIs {
		p, ok := d.ids.URISANs[u.String()]
		if !ok {
			continue
		}
		if found != nil && found.Name != p.Name {
			return Principal{}, status.Error(codes.Unauthenticated, "client certificate URI SANs map to more than one Principal")
		}
		found = &p
	}
	if found == nil {
		return Principal{}, status.Error(codes.Unauthenticated, "client certificate has no URI SAN of a configured Principal")
	}
	return *found, nil
}

// authorize authenticates the caller of method and checks its scope. d.mu
// is held.
func (d *Directory) authorize(info credentials.AuthInfo, method string) (Principal, string, error) {
	p, err := d.identify(info)
	if err != nil {
		return Principal{}, "", err
	}
	service, _, _ := strings.Cut(strings.TrimPrefix(method, "/"), "/")
	scope, ok := d.scopes[service]
	if !ok {
		return Principal{}, "", status.Errorf(codes.PermissionDenied, "service %s is not served", service)
	}
	if !p.Has(scope) {
		return Principal{}, "", status.Errorf(codes.PermissionDenied, "Principal %q lacks the %s scope", p.Name, scope)
	}
	return p, scope, nil
}

func authInfo(ctx context.Context) (credentials.AuthInfo, error) {
	pr, ok := peer.FromContext(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "no peer information")
	}
	return pr.AuthInfo, nil
}

// UnaryInterceptor authenticates and authorizes unary calls.
func (d *Directory) UnaryInterceptor(ctx context.Context, req any, info *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
	ai, err := authInfo(ctx)
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	p, _, err := d.authorize(ai, info.FullMethod)
	d.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return h(context.WithValue(ctx, principalKey{}, p), req)
}

// StreamInterceptor authenticates and authorizes streaming calls, and
// tracks each stream so that Set can close it. A revoked stream's context
// is cancelled and the call ends with the revocation status.
func (d *Directory) StreamInterceptor(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, h grpc.StreamHandler) error {
	ai, err := authInfo(ss.Context())
	if err != nil {
		return err
	}
	d.mu.Lock()
	p, scope, err := d.authorize(ai, info.FullMethod)
	if err != nil {
		d.mu.Unlock()
		return err
	}
	ctx, cancel := context.WithCancelCause(context.WithValue(ss.Context(), principalKey{}, p))
	s := &liveStream{info: ai, name: p.Name, scope: scope, cancel: cancel}
	d.streams[s] = struct{}{}
	d.mu.Unlock()

	err = h(srv, &authedStream{ServerStream: ss, ctx: ctx})

	d.mu.Lock()
	delete(d.streams, s)
	if s.revoked != nil {
		err = s.revoked
	}
	d.mu.Unlock()
	cancel(nil)
	return err
}

type authedStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s *authedStream) Context() context.Context { return s.ctx }
