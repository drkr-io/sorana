package config

import (
	"fmt"
	"net/netip"
	"net/url"
	"path/filepath"
	"strings"
	"time"
)

// DefaultMatrixDeviceName is the display name of the Matrix device that
// `sorana matrix login` creates when matrix.device_name is unset.
const DefaultMatrixDeviceName = "Sorana"

// DefaultRingTimeout is how long the Agent has to answer a Matrix call
// when matrix.ring_timeout is unset.
const DefaultRingTimeout = 30 * time.Second

// Matrix configures the optional Matrix adapter (ADR 0001): its own
// device of the assistant's Matrix user. The adapter is off when the
// section is absent.
type Matrix struct {
	// Homeserver is the client-server API base URL, such as
	// "https://matrix.example.org".
	Homeserver string `yaml:"homeserver"`
	// UserID is the assistant's Matrix user, such as
	// "@assistant:example.org".
	UserID string `yaml:"user_id"`
	// DataDir holds the device's crypto store and its credentials file.
	// It is created 0700 if missing.
	DataDir string `yaml:"data_dir"`
	// DeviceName is the display name of the device that `sorana matrix
	// login` creates; DefaultMatrixDeviceName when unset.
	DeviceName string `yaml:"device_name,omitempty"`
	// Password is the assistant user's password, used only by `sorana
	// matrix login`, so the daemon never resolves it. Unset, the command
	// prompts for it or takes an SSO login token instead.
	Password *SecretRef `yaml:"password,omitempty"`
	// AllowUsers are the Matrix users whose calls the adapter answers: in
	// a direct room with only them and the assistant, or in a room of
	// AllowRooms. Calls from anyone else are ignored. Empty answers none.
	AllowUsers []string `yaml:"allow_users,omitempty"`
	// AllowRooms are room IDs, beyond direct rooms, where calls from
	// AllowUsers are answered.
	AllowRooms []string `yaml:"allow_rooms,omitempty"`
	// RingTimeout is how long the Agent has to accept or reject a call;
	// DefaultRingTimeout when unset.
	RingTimeout time.Duration `yaml:"ring_timeout,omitempty"`
	// Foci limits the SFUs and token services that remote call members
	// name. They must be HTTPS (or WSS) on public addresses.
	Foci MatrixFoci `yaml:"foci,omitempty"`
}

// MatrixFoci limits the URLs of remote call members' foci.
type MatrixFoci struct {
	// Domains, if set, are the only hosts allowed: "example.org" allows
	// that host only, "*.example.org" any of its subdomains.
	Domains []string `yaml:"domains,omitempty"`
	// PrivateNetworks are CIDR prefixes allowed although they are private,
	// loopback or link-local, such as "10.0.0.0/8" for an SFU on the LAN.
	PrivateNetworks []string `yaml:"private_networks,omitempty"`
}

// CryptoStorePath is the device's SQLite crypto store.
func (m *Matrix) CryptoStorePath() string { return filepath.Join(m.DataDir, "crypto.db") }

// CredentialsPath is the 0600 file holding the device's access token,
// device ID and crypto store pickle key.
func (m *Matrix) CredentialsPath() string { return filepath.Join(m.DataDir, "credentials.json") }

func (m *Matrix) applyDefaults() {
	if m != nil && m.DeviceName == "" {
		m.DeviceName = DefaultMatrixDeviceName
	}
	if m != nil && m.RingTimeout == 0 {
		m.RingTimeout = DefaultRingTimeout
	}
}

func (m *Matrix) validate(p *problems) {
	if m == nil {
		return
	}
	if u, err := url.Parse(m.Homeserver); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		p.add("matrix.homeserver", fmt.Sprintf("%q is not an http or https URL", m.Homeserver))
	}
	if local, server, ok := strings.Cut(strings.TrimPrefix(m.UserID, "@"), ":"); !strings.HasPrefix(m.UserID, "@") || !ok || local == "" || server == "" {
		p.add("matrix.user_id", fmt.Sprintf("%q is not a Matrix user ID like @assistant:example.org", m.UserID))
	}
	switch {
	case m.DataDir == "":
		p.add("matrix.data_dir", "required")
	case !filepath.IsAbs(m.DataDir):
		p.add("matrix.data_dir", fmt.Sprintf("%q is not an absolute path", m.DataDir))
	}
	if m.Password != nil {
		m.Password.validate("matrix.password", p)
	}
	for i, u := range m.AllowUsers {
		if local, server, ok := strings.Cut(strings.TrimPrefix(u, "@"), ":"); !strings.HasPrefix(u, "@") || !ok || local == "" || server == "" {
			p.add(fmt.Sprintf("matrix.allow_users[%d]", i), fmt.Sprintf("%q is not a Matrix user ID", u))
		}
	}
	for i, r := range m.AllowRooms {
		if !strings.HasPrefix(r, "!") {
			p.add(fmt.Sprintf("matrix.allow_rooms[%d]", i), fmt.Sprintf("%q is not a room ID like !abc:example.org", r))
		}
	}
	if m.RingTimeout < 0 {
		p.add("matrix.ring_timeout", "must not be negative")
	}
	for i, d := range m.Foci.Domains {
		if h := strings.TrimPrefix(d, "*."); h == "" || strings.ContainsAny(h, "*/:") {
			p.add(fmt.Sprintf("matrix.foci.domains[%d]", i), fmt.Sprintf("%q is not a host name or *.domain", d))
		}
	}
	for i, n := range m.Foci.PrivateNetworks {
		if _, err := netip.ParsePrefix(n); err != nil {
			p.add(fmt.Sprintf("matrix.foci.private_networks[%d]", i), fmt.Sprintf("%q is not a CIDR prefix", n))
		}
	}
}
