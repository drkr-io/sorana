package auth

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"os"

	"google.golang.org/grpc/credentials"
)

// TLSMaterial is the remote listener's server certificate and the
// operator CA its callers' certificates must chain to.
type TLSMaterial struct {
	roots  *x509.CertPool
	config *tls.Config
}

// LoadTLS reads a PEM server certificate chain, its private key and the
// operator CA.
func LoadTLS(certFile, keyFile, clientCAFile string) (*TLSMaterial, error) {
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("auth: server certificate: %w", err)
	}
	ca, err := os.ReadFile(clientCAFile)
	if err != nil {
		return nil, fmt.Errorf("auth: client CA: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return nil, fmt.Errorf("auth: client CA %s holds no PEM certificate", clientCAFile)
	}
	return &TLSMaterial{
		roots: roots,
		config: &tls.Config{
			MinVersion:   tls.VersionTLS13,
			ClientAuth:   tls.RequireAndVerifyClientCert,
			ClientCAs:    roots,
			Certificates: []tls.Certificate{cert},
		},
	}, nil
}

// verify checks a client certificate chain, leaf first, against the
// operator CA.
func (m *TLSMaterial) verify(chain []*x509.Certificate) error {
	inter := x509.NewCertPool()
	for _, c := range chain[1:] {
		inter.AddCert(c)
	}
	_, err := chain[0].Verify(x509.VerifyOptions{
		Roots:         m.roots,
		Intermediates: inter,
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	})
	return err
}

// tlsConfig serves each TLS handshake the current material, so Set
// rotates certificates without a restart.
func (d *Directory) tlsConfig(*tls.ClientHelloInfo) (*tls.Config, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ids.TLS == nil {
		return nil, errors.New("auth: remote callers are not accepted")
	}
	return d.ids.TLS.config, nil
}

func newTLSCredentials(get func(*tls.ClientHelloInfo) (*tls.Config, error)) credentials.TransportCredentials {
	return credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS13, GetConfigForClient: get})
}

// Credentials returns the server transport credentials of the Directory's
// listeners: Unix-socket connections are identified by peer UID (see
// PeerInfo), and every other connection must complete a TLS 1.3 handshake
// with a client certificate from the operator CA. No connection is ever
// served in plaintext.
func (d *Directory) Credentials() credentials.TransportCredentials {
	return serverCreds{tls: d.tls}
}

type serverCreds struct {
	tls credentials.TransportCredentials
}

// ServerHandshake reads the peer UID of a Unix-socket connection and runs
// mutual TLS on any other.
func (c serverCreds) ServerHandshake(conn net.Conn) (net.Conn, credentials.AuthInfo, error) {
	if uc, ok := conn.(*net.UnixConn); ok {
		return peerHandshake(uc)
	}
	return c.tls.ServerHandshake(conn)
}

// ClientHandshake refuses: these credentials are server-side only.
func (serverCreds) ClientHandshake(context.Context, string, net.Conn) (net.Conn, credentials.AuthInfo, error) {
	return nil, nil, errors.New("auth: server credentials are server-side only")
}

// Info names the protocol.
func (serverCreds) Info() credentials.ProtocolInfo {
	return credentials.ProtocolInfo{SecurityProtocol: "sorana-peercred-or-tls"}
}

// Clone returns the credentials; they share the Directory's state.
func (c serverCreds) Clone() credentials.TransportCredentials { return c }

// OverrideServerName is a no-op: there is no server name to verify.
func (serverCreds) OverrideServerName(string) error { return nil }
