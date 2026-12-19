package config

import (
	"fmt"
	"net"
	"strings"
)

// Remote is the TCP listener for callers on other hosts. It always speaks
// TLS 1.3 with client certificates: Sorana never serves plaintext TCP,
// not even on loopback.
type Remote struct {
	// Address is the host:port to listen on.
	Address string `yaml:"address"`
	TLS     *TLS   `yaml:"tls"`
}

// TLS is the remote listener's certificate material, in PEM files. SIGHUP
// reloads all three.
type TLS struct {
	// CertFile is the server certificate chain.
	CertFile string `yaml:"cert_file"`
	// KeyFile is the server certificate's private key.
	KeyFile string `yaml:"key_file"`
	// ClientCAFile is the operator CA that client certificates must chain
	// to. Callers are then matched to Principals by exact URI SAN.
	ClientCAFile string `yaml:"client_ca_file"`
}

func (c *Config) validateRemote(p *problems) {
	r := c.Remote
	if r == nil {
		return
	}
	if r.Address == "" {
		p.add("remote.address", "required: the host:port to listen on")
	} else if _, port, err := net.SplitHostPort(r.Address); err != nil || port == "" {
		p.add("remote.address", fmt.Sprintf("%q is not a host:port address", r.Address))
	}
	if r.TLS == nil {
		p.add("remote.tls", "required: a plaintext TCP listener is not allowed; set cert_file, key_file and client_ca_file")
		return
	}
	for _, f := range []struct{ path, v string }{
		{"remote.tls.cert_file", r.TLS.CertFile},
		{"remote.tls.key_file", r.TLS.KeyFile},
		{"remote.tls.client_ca_file", r.TLS.ClientCAFile},
	} {
		if strings.TrimSpace(f.v) == "" {
			p.add(f.path, "required: a plaintext TCP listener is not allowed")
		}
	}
}
