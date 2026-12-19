//go:build unix

package daemon_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/config"
	"drkr.io/sorana/internal/daemon"
)

const (
	agentSAN   = "spiffe://sorana.test/agent"
	controlSAN = "spiffe://sorana.test/control"
)

// pki is a test CA.
type pki struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pool *x509.CertPool
	pem  []byte
}

func newPKI(t *testing.T) *pki {
	t.Helper()
	key := newKey(t)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "sorana test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return &pki{cert: cert, key: key, pool: pool, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

func newKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// issue signs a leaf certificate and returns it with its PEM encodings.
func (p *pki) issue(t *testing.T, tmpl *x509.Certificate) (tls.Certificate, []byte, []byte) {
	t.Helper()
	key := newKey(t)
	tmpl.SerialNumber = big.NewInt(time.Now().UnixNano())
	tmpl.NotBefore = time.Now().Add(-time.Hour)
	tmpl.NotAfter = time.Now().Add(time.Hour)
	tmpl.KeyUsage = x509.KeyUsageDigitalSignature
	der, err := x509.CreateCertificate(rand.Reader, tmpl, p.cert, &key.PublicKey, p.key)
	if err != nil {
		t.Fatal(err)
	}
	kder, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kder})
	c, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	return c, certPEM, keyPEM
}

// client issues a client certificate with one URI SAN.
func (p *pki) client(t *testing.T, san string) tls.Certificate {
	t.Helper()
	u, err := url.Parse(san)
	if err != nil {
		t.Fatal(err)
	}
	c, _, _ := p.issue(t, &x509.Certificate{
		Subject:     pkix.Name{CommonName: "client"},
		URIs:        []*url.URL{u},
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	})
	return c
}

// remoteEnv is a daemon with a remote listener and its PKI.
type remoteEnv struct {
	*harness
	ca      *pki
	addr    net.Addr
	cfgPath string
	sock    string
	tlsYAML string
}

// remoteConfig is a config with the Unix Principal "local" (call-control),
// the given mTLS Principals and the remote listener.
func (e *remoteEnv) remoteConfig(agent, principals string) string {
	return fmt.Sprintf(`
socket: {path: %s}
agent: %s
principals:
  - {name: local, unix_uid: %d, scopes: [call-control]}
%s
remote:
  address: 127.0.0.1:0
  tls: %s
providers:
  asr: {kind: fake}
  tts: {kind: fake, sample_rate: 48000}
`, e.sock, agent, os.Getuid(), principals, e.tlsYAML)
}

const defaultPrincipals = `  - {name: agent, mtls_uri_san: "` + agentSAN + `", scopes: [agent]}
  - {name: control, mtls_uri_san: "` + controlSAN + `", scopes: [call-control]}`

// startRemote serves a config with the Principals "agent" (agent scope)
// and "control" (call-control scope) on mTLS. On SIGHUP the daemon
// reloads the config file.
func startRemote(t *testing.T) *remoteEnv {
	t.Helper()
	dir := tempDir(t)
	ca := newPKI(t)
	_, certPEM, keyPEM := ca.issue(t, &x509.Certificate{
		Subject:     pkix.Name{CommonName: "localhost"},
		DNSNames:    []string{"localhost"},
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	})
	files := map[string][]byte{"ca.pem": ca.pem, "server.pem": certPEM, "server-key.pem": keyPEM}
	for name, b := range files {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	e := &remoteEnv{
		ca:      ca,
		cfgPath: filepath.Join(dir, "config.yaml"),
		sock:    filepath.Join(dir, "run", "agent.sock"),
		tlsYAML: fmt.Sprintf("{cert_file: %s, key_file: %s, client_ca_file: %s}",
			filepath.Join(dir, "server.pem"), filepath.Join(dir, "server-key.pem"), filepath.Join(dir, "ca.pem")),
	}
	e.writeConfig(t, "agent", defaultPrincipals)
	cfg, err := config.Load(e.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	h, addrs := serve(t, cfg, daemon.Options{
		Version: "1.2.3",
		Reload:  func() (*config.Config, error) { return config.Load(e.cfgPath) },
	})
	e.harness, e.addr = h, addrs[1]
	return e
}

func (e *remoteEnv) writeConfig(t *testing.T, agent, principals string) {
	t.Helper()
	if err := os.WriteFile(e.cfgPath, []byte(e.remoteConfig(agent, principals)), 0o600); err != nil {
		t.Fatal(err)
	}
}

// dial returns a gRPC connection to the remote listener with cert.
func (e *remoteEnv) dial(t *testing.T, cert tls.Certificate) *grpc.ClientConn {
	t.Helper()
	creds := credentials.NewTLS(&tls.Config{Certificates: []tls.Certificate{cert}, RootCAs: e.ca.pool})
	conn, err := grpc.NewClient(e.addr.String(), grpc.WithTransportCredentials(creds))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func TestMTLSScopesPerRPC(t *testing.T) {
	e := startRemote(t)
	ctx := t.Context()
	agent := e.dial(t, e.ca.client(t, agentSAN))
	control := e.dial(t, e.ca.client(t, controlSAN))

	// A call-control-only Principal cannot open Agent.Connect.
	s, err := soranav1.NewAgentClient(control).Connect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.Recv()
	wantCode(t, err, codes.PermissionDenied)

	// An agent-only Principal cannot Attach.
	_, err = soranav1.NewCallControlClient(agent).Attach(ctx, fakeJoin())
	wantCode(t, err, codes.PermissionDenied)

	connect(ctx, t, soranav1.NewAgentClient(agent))
	r, err := soranav1.NewCallControlClient(control).Attach(ctx, fakeJoin())
	if err != nil {
		t.Fatalf("Attach by the call-control Principal: %v", err)
	}
	if _, err := soranav1.NewCallControlClient(control).Detach(ctx, &soranav1.DetachRequest{SessionId: r.GetSessionId()}); err != nil {
		t.Fatal(err)
	}
}

func TestMTLSWrongSANIsRefused(t *testing.T) {
	e := startRemote(t)
	ctx := t.Context()
	for _, san := range []string{
		"spiffe://sorana.test/other",
		"spiffe://sorana.test/agent/x", // a prefix match is not a match
		"spiffe://sorana.test/Agent",
	} {
		conn := e.dial(t, e.ca.client(t, san))
		_, err := soranav1.NewCallControlClient(conn).Attach(ctx, fakeJoin())
		wantCode(t, err, codes.Unauthenticated)
		s, err := soranav1.NewAgentClient(conn).Connect(ctx)
		if err != nil {
			t.Fatal(err)
		}
		_, err = s.Recv()
		wantCode(t, err, codes.Unauthenticated)
	}
}

func TestMTLSUntrustedCAIsRefused(t *testing.T) {
	e := startRemote(t)
	other := newPKI(t)
	conn := e.dial(t, other.client(t, controlSAN))
	_, err := soranav1.NewCallControlClient(conn).Attach(t.Context(), fakeJoin())
	wantCode(t, err, codes.Unavailable)
}

func TestRemoteListenerRefusesTLS12AndPlaintext(t *testing.T) {
	e := startRemote(t)
	cert := e.ca.client(t, controlSAN)
	dial := func(maxVersion uint16) error {
		c, err := tls.Dial("tcp", e.addr.String(), &tls.Config{
			Certificates: []tls.Certificate{cert},
			RootCAs:      e.ca.pool,
			MaxVersion:   maxVersion,
			NextProtos:   []string{"h2"},
		})
		if err == nil {
			_ = c.Close()
		}
		return err
	}
	if err := dial(tls.VersionTLS13); err != nil {
		t.Fatalf("TLS 1.3 handshake: %v", err)
	}
	if err := dial(tls.VersionTLS12); err == nil {
		t.Fatal("TLS 1.2 handshake succeeded")
	}

	conn, err := grpc.NewClient(e.addr.String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_, err = soranav1.NewCallControlClient(conn).Attach(t.Context(), fakeJoin())
	wantCode(t, err, codes.Unavailable)
}

func TestSIGHUPClosesRemovedPrincipalStream(t *testing.T) {
	e := startRemote(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	agent := soranav1.NewAgentClient(e.dial(t, e.ca.client(t, agentSAN)))
	old := connect(ctx, t, agent)

	// A reload that keeps the Agent keeps its stream: a new stream then
	// replaces it rather than finding it closed.
	cfg, err := config.Load(e.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.d.Reload(cfg); err != nil {
		t.Fatal(err)
	}
	s := connect(ctx, t, agent)
	wantCode(t, recvErr(old), codes.Aborted)

	// Replace the Agent with a new Principal and drop "agent".
	e.writeConfig(t, "agent2", `  - {name: agent2, mtls_uri_san: "spiffe://sorana.test/agent2", scopes: [agent]}`)
	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	wantCode(t, recvErr(s), codes.Unauthenticated)

	// The removed Principal can no longer call at all.
	st, err := agent.Connect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.Recv()
	wantCode(t, err, codes.Unauthenticated)
}

func TestReloadRefusesListenerChanges(t *testing.T) {
	e := startRemote(t)
	cfg, err := config.Load(e.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Socket.Path += ".new"
	if err := e.d.Reload(cfg); err == nil {
		t.Fatal("Reload accepted a new socket path")
	}
	cfg, _ = config.Load(e.cfgPath)
	cfg.Remote = nil
	if err := e.d.Reload(cfg); err == nil {
		t.Fatal("Reload accepted removing the remote listener")
	}
}

func TestSocketGroupMode(t *testing.T) {
	gid := os.Getgid()
	// Prefer a supplementary group, so the daemon must change ownership.
	if groups, err := os.Getgroups(); err == nil {
		for _, g := range groups {
			if g != gid {
				gid = g
				break
			}
		}
	}
	sock := filepath.Join(tempDir(t), "run", "agent.sock")
	cfg, err := config.Parse(fmt.Appendf(nil, `
socket: {path: %s, group: "%d"}
agent: tester
principals:
  - {name: tester, unix_uid: %d, scopes: [agent]}
providers:
  asr: {kind: fake}
  tts: {kind: fake, sample_rate: 48000}
`, sock, gid, os.Getuid()))
	if err != nil {
		t.Fatal(err)
	}
	h, _ := serve(t, cfg, daemon.Options{Version: "1.2.3"})
	for _, c := range []struct {
		path string
		mode os.FileMode
	}{{filepath.Dir(sock), 0o750}, {sock, 0o660}} {
		fi, err := os.Stat(c.path)
		if err != nil {
			t.Fatal(err)
		}
		if got := fi.Mode().Perm(); got != c.mode {
			t.Errorf("%s mode %v, want %v", c.path, got, c.mode)
		}
		if got := fi.Sys().(*syscall.Stat_t).Gid; int(got) != gid {
			t.Errorf("%s group %d, want %d", c.path, got, gid)
		}
	}
	h.connect(t.Context())
}
