// Package config is the daemon's YAML configuration: its schema, loading,
// defaults and validation. Secrets are never inline; secret fields are
// SecretRefs to environment variables or files.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// DefaultMaxSessions is the default cap on concurrent Sessions.
const DefaultMaxSessions = 4

// Scopes a Principal can hold.
const (
	ScopeAgent       = "agent"
	ScopeCallControl = "call-control"
)

// TTSRates are the TTS output rates Sorana accepts, in Hz.
var TTSRates = []int{16000, 24000, 48000}

// Provider kinds this build implements. Provider slices add theirs.
var (
	ASRKinds = []string{"fake", ASROpenAI, ASRRealtime}
	TTSKinds = []string{"fake", TTSOpenAI, TTSCartesia}
)

// Config is the daemon configuration.
type Config struct {
	Socket   Socket   `yaml:"socket"`
	Sessions Sessions `yaml:"sessions"`
	// Agent names the Principal of the one Agent this daemon serves.
	Agent      string      `yaml:"agent"`
	Principals []Principal `yaml:"principals"`
	Providers  Providers   `yaml:"providers"`
	// Remote is the mTLS listener for callers on other hosts; none when
	// unset.
	Remote *Remote `yaml:"remote,omitempty"`
	// Matrix enables the Matrix adapter; off when unset.
	Matrix *Matrix `yaml:"matrix,omitempty"`
	// Models configures local inference files.
	Models Models `yaml:"models"`
	// Telemetry configures OTLP export and log pseudonymisation.
	Telemetry Telemetry `yaml:"telemetry"`
	// Reactions configures Reaction and local-notice assets.
	Reactions Reactions `yaml:"reactions"`
	// Acoustic configures acoustic observations.
	Acoustic Acoustic `yaml:"acoustic"`
	// Timeline enables Session timelines; off when unset.
	Timeline *Timeline `yaml:"timeline,omitempty"`
	// Usage prices usage and sets budgets; usage is reported either way.
	Usage *Usage `yaml:"usage,omitempty"`
	// Speculation configures speculative Drafts; off by default.
	Speculation Speculation `yaml:"speculation,omitempty"`
}

// Socket is the local Unix-socket listener.
type Socket struct {
	// Path defaults to $XDG_RUNTIME_DIR/sorana/agent.sock on Linux and
	// ~/.sorana/run/agent.sock on macOS.
	Path string `yaml:"path"`
	// Group, a group name or numeric GID, opens the socket to other UIDs
	// in that group: the directory becomes 0750 and the socket 0660, both
	// owned by the group. Unset keeps the socket to this process's UID.
	Group string `yaml:"group,omitempty"`
}

// Sessions bounds concurrent Sessions and each Session's Agent traffic.
type Sessions struct {
	// Max is the concurrent Session cap; DefaultMaxSessions when unset.
	Max int `yaml:"max"`
	// Grace is how long a Session outlives its Agent's disconnect, from
	// detection, before a goodbye plays and the call ends. Default 30 s.
	Grace time.Duration `yaml:"grace,omitempty"`
	// Replay is how many recent engine-to-Agent messages each Session
	// keeps for resume. Default 512.
	Replay int `yaml:"replay,omitempty"`
	// MaxPending is how many Responses may wait for the Floor. Default 8.
	MaxPending int `yaml:"max_pending,omitempty"`
	// MaxText is how many code points of a Response's text may wait to be
	// synthesised. Default 4,000.
	MaxText int `yaml:"max_text,omitempty"`
	// Shutdown bounds a SIGTERM shutdown: Sessions say goodbye (at most
	// 5 s each, in parallel), Matrix calls are left and the Agent gets the
	// last messages; whatever is still running then is cut. Default 15 s.
	Shutdown time.Duration `yaml:"shutdown,omitempty"`
}

// Session continuity and limit defaults.
const (
	DefaultGrace      = 30 * time.Second
	DefaultReplay     = 512
	DefaultMaxPending = 8
	DefaultMaxText    = 4000
	DefaultShutdown   = 15 * time.Second
)

// Principal maps one caller identity to scopes. Exactly one of UnixUID
// and MTLSURISAN identifies it.
type Principal struct {
	Name string `yaml:"name"`
	// UnixUID matches the peer UID of a Unix-socket connection.
	UnixUID *uint32 `yaml:"unix_uid,omitempty"`
	// MTLSURISAN matches a client certificate's URI SAN exactly.
	MTLSURISAN string   `yaml:"mtls_uri_san,omitempty"`
	Scopes     []string `yaml:"scopes"`
}

// Providers configures the speech providers every Session shares.
type Providers struct {
	ASR  ASR  `yaml:"asr"`
	TTS  TTS  `yaml:"tts"`
	VAD  VAD  `yaml:"vad"`
	Turn Turn `yaml:"turn"`
	// Cooldown is how long a provider that hit a 429 or its quota is
	// skipped; DefaultCooldown when unset.
	Cooldown time.Duration `yaml:"cooldown,omitempty"`
}

// ASR configures the speech-to-text provider.
type ASR struct {
	Kind string `yaml:"kind"`
	// Name identifies the provider in errors, health events and usage;
	// Kind when unset. Names are unique among the primary and failover
	// entries.
	Name   string     `yaml:"name,omitempty"`
	APIKey *SecretRef `yaml:"api_key,omitempty"`
	// BaseURL is the API root of an openai provider, such as
	// "https://host/v1"; the WebSocket endpoint of an openai_realtime
	// provider, such as "wss://api.openai.com/v1/realtime" (Speaches
	// takes its model and language as query parameters here too).
	BaseURL string `yaml:"base_url,omitempty"`
	Model   string `yaml:"model,omitempty"`
	// Language is an optional ISO-639-1 hint sent to an openai provider.
	Language string `yaml:"language,omitempty"`
	// Paid marks a provider billed per use. A paid provider may be the
	// primary but is never a failover target.
	Paid bool `yaml:"paid,omitempty"`
	// MaxSegment force-cuts batch segments that run this long without a
	// pause; DefaultMaxSegment when unset. Primary only.
	MaxSegment time.Duration `yaml:"max_segment,omitempty"`
	// Partials, for an openai_realtime provider, says the server sends
	// transcript deltas, which drive the 2-word barge-in rule; true when
	// unset. Set it false for servers that send only final transcripts,
	// such as Speaches.
	Partials *bool `yaml:"partials,omitempty"`
	// IdleTimeout closes an openai_realtime connection this long after
	// the last speech; 15 s when unset. Primary only; it applies to every
	// entry.
	IdleTimeout time.Duration `yaml:"idle_timeout,omitempty"`
	// Script makes a fake provider speak: every fake:// Session hears one
	// utterance per entry, and the fake ASR transcribes them in order. For
	// client integration tests and demos; kind fake only.
	Script []string `yaml:"script,omitempty"`
	// Failover lists alternatives tried in order at Session start when
	// the primary is exhausted. Primary only; opt-in.
	Failover []ASR `yaml:"failover,omitempty"`
}

// TTS configures the text-to-speech provider.
type TTS struct {
	Kind string `yaml:"kind"`
	// SampleRate is the provider's output rate: 16000, 24000 or 48000 Hz.
	SampleRate int        `yaml:"sample_rate"`
	APIKey     *SecretRef `yaml:"api_key,omitempty"`
	// BaseURL is the provider endpoint: the API root, such as
	// "https://host/v1", for openai; the WebSocket URL for cartesia.
	BaseURL string `yaml:"base_url,omitempty"`
	Model   string `yaml:"model,omitempty"`
	Voice   string `yaml:"voice,omitempty"`
	// Expressions maps Expression kind/value pairs to this model and
	// voice's syntax. Pairs it does not map are dropped.
	Expressions []ExpressionSyntax `yaml:"expressions,omitempty"`
	// Name, Paid and Failover are as for ASR.
	Name     string `yaml:"name,omitempty"`
	Paid     bool   `yaml:"paid,omitempty"`
	Failover []TTS  `yaml:"failover,omitempty"`
}

// Load reads, defaults and validates the config file at path.
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	c, err := Parse(b)
	if err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	return c, nil
}

// Parse decodes, defaults and validates a YAML config. Unknown fields are
// errors. A validation failure is a *ValidationError.
func Parse(b []byte) (*Config, error) {
	var c Config
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errors.New("more than one YAML document")
	}
	c.applyDefaults()
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

func (c *Config) applyDefaults() {
	if c.Sessions.Max == 0 {
		c.Sessions.Max = DefaultMaxSessions
	}
	if c.Sessions.Grace == 0 {
		c.Sessions.Grace = DefaultGrace
	}
	if c.Sessions.Replay == 0 {
		c.Sessions.Replay = DefaultReplay
	}
	if c.Sessions.MaxPending == 0 {
		c.Sessions.MaxPending = DefaultMaxPending
	}
	if c.Sessions.MaxText == 0 {
		c.Sessions.MaxText = DefaultMaxText
	}
	if c.Sessions.Shutdown == 0 {
		c.Sessions.Shutdown = DefaultShutdown
	}
	if c.Socket.Path == "" {
		c.Socket.Path = defaultSocketPath()
	}
	c.Matrix.applyDefaults()
	c.applyModelDefaults()
	c.applyTelemetryDefaults()
	c.applyInferenceDefaults()
}

// defaultSocketPath returns "" when the platform default cannot be
// derived; validation reports it.
func defaultSocketPath() string {
	if runtime.GOOS == "darwin" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		return filepath.Join(home, ".sorana", "run", "agent.sock")
	}
	if d := os.Getenv("XDG_RUNTIME_DIR"); d != "" {
		return filepath.Join(d, "sorana", "agent.sock")
	}
	return ""
}

// Validate reports every problem in c, each with its field path.
func (c *Config) Validate() error {
	var p problems
	switch {
	case c.Socket.Path == "":
		p.add("socket.path", "not set, and no platform default ($XDG_RUNTIME_DIR is unset)")
	case !filepath.IsAbs(c.Socket.Path):
		p.add("socket.path", fmt.Sprintf("%q is not an absolute path", c.Socket.Path))
	case len(c.Socket.Path) > MaxSocketPath:
		p.add("socket.path", fmt.Sprintf("%d bytes long; the platform limit is %d", len(c.Socket.Path), MaxSocketPath))
	}
	if c.Sessions.Max < 1 {
		p.add("sessions.max", fmt.Sprintf("%d; must be at least 1", c.Sessions.Max))
	}
	if c.Sessions.Grace < 0 {
		p.add("sessions.grace", fmt.Sprintf("%v; must be positive", c.Sessions.Grace))
	}
	if c.Sessions.Shutdown < 0 {
		p.add("sessions.shutdown", fmt.Sprintf("%v; must be positive", c.Sessions.Shutdown))
	}
	for _, f := range []struct {
		name string
		v    int
	}{{"sessions.replay", c.Sessions.Replay}, {"sessions.max_pending", c.Sessions.MaxPending}, {"sessions.max_text", c.Sessions.MaxText}} {
		if f.v < 1 {
			p.add(f.name, fmt.Sprintf("%d; must be at least 1", f.v))
		}
	}
	c.validatePrincipals(&p)
	c.validateProviders(&p)
	c.validateRemote(&p)
	c.Matrix.validate(&p)
	c.validateModels(&p)
	c.validateTelemetry(&p)
	c.validateInference(&p)
	c.validateReactions(&p)
	c.validateTimeline(&p)
	c.validateUsage(&p)
	c.validateSpeculation(&p)
	return p.err()
}

func (c *Config) validatePrincipals(p *problems) {
	if len(c.Principals) == 0 {
		p.add("principals", "at least one Principal is required")
	}
	names := map[string]bool{}
	uids := map[uint32]bool{}
	sans := map[string]bool{}
	for i, pr := range c.Principals {
		path := fmt.Sprintf("principals[%d]", i)
		switch {
		case pr.Name == "":
			p.add(path+".name", "required")
		case names[pr.Name]:
			p.add(path+".name", fmt.Sprintf("duplicate Principal %q", pr.Name))
		}
		names[pr.Name] = true

		switch {
		case pr.UnixUID == nil && pr.MTLSURISAN == "":
			p.add(path, "set one of unix_uid and mtls_uri_san")
		case pr.UnixUID != nil && pr.MTLSURISAN != "":
			p.add(path, "set exactly one of unix_uid and mtls_uri_san")
		case pr.UnixUID != nil:
			if uids[*pr.UnixUID] {
				p.add(path+".unix_uid", fmt.Sprintf("UID %d is already mapped", *pr.UnixUID))
			}
			uids[*pr.UnixUID] = true
		default:
			if u, err := url.Parse(pr.MTLSURISAN); err != nil || u.Scheme == "" {
				p.add(path+".mtls_uri_san", fmt.Sprintf("%q is not an absolute URI", pr.MTLSURISAN))
			} else if sans[pr.MTLSURISAN] {
				p.add(path+".mtls_uri_san", fmt.Sprintf("%q is already mapped", pr.MTLSURISAN))
			}
			sans[pr.MTLSURISAN] = true
		}

		if len(pr.Scopes) == 0 {
			p.add(path+".scopes", "at least one scope is required")
		}
		for j, s := range pr.Scopes {
			sp := fmt.Sprintf("%s.scopes[%d]", path, j)
			switch {
			case s != ScopeAgent && s != ScopeCallControl:
				p.add(sp, fmt.Sprintf("unknown scope %q; use %s or %s", s, ScopeAgent, ScopeCallControl))
			case slices.Contains(pr.Scopes[:j], s):
				p.add(sp, fmt.Sprintf("duplicate scope %q", s))
			}
		}
	}

	if c.Agent == "" {
		p.add("agent", "required: the name of the Agent's Principal")
		return
	}
	i := slices.IndexFunc(c.Principals, func(pr Principal) bool { return pr.Name == c.Agent })
	switch {
	case i < 0:
		p.add("agent", fmt.Sprintf("no Principal named %q", c.Agent))
	case !slices.Contains(c.Principals[i].Scopes, ScopeAgent):
		p.add("agent", fmt.Sprintf("Principal %q lacks the %s scope", c.Agent, ScopeAgent))
	}
}

func (c *Config) validateProviders(p *problems) {
	c.Providers.validate(p)
	for _, s := range c.secrets() {
		s.ref.validate(s.path, p)
	}
}

func validateKind(p *problems, path, kind string, known []string) {
	switch {
	case kind == "":
		p.add(path, fmt.Sprintf("required; one of %s", strings.Join(known, ", ")))
	case !slices.Contains(known, kind):
		p.add(path, fmt.Sprintf("unknown kind %q; one of %s", kind, strings.Join(known, ", ")))
	}
}

type secretField struct {
	path string
	ref  *SecretRef
}

// secrets lists every set secret field. New secret fields go here.
func (c *Config) secrets() []secretField {
	var s []secretField
	for _, f := range []secretField{
		{"providers.asr.api_key", c.Providers.ASR.APIKey},
		{"providers.tts.api_key", c.Providers.TTS.APIKey},
	} {
		if f.ref != nil {
			s = append(s, f)
		}
	}
	s = append(s, c.Providers.failoverSecrets()...)
	return s
}

// ResolveSecrets checks that every secret reference resolves to a value.
func (c *Config) ResolveSecrets() error {
	var p problems
	for _, s := range c.secrets() {
		if _, err := s.ref.Resolve(); err != nil {
			p.add(s.path, err.Error())
		}
	}
	return p.err()
}

// Dump writes c as YAML. Secret fields show their reference, never a
// value.
func (c *Config) Dump(w io.Writer) error {
	enc := yaml.NewEncoder(w)
	enc.SetIndent(2)
	if err := enc.Encode(c); err != nil {
		return err
	}
	return enc.Close()
}

// Problem is one invalid field.
type Problem struct {
	// Path is the field's path, for example "providers.tts.sample_rate".
	Path    string
	Message string
}

// ValidationError lists every invalid field of a config.
type ValidationError struct {
	Problems []Problem
}

func (e *ValidationError) Error() string {
	var b strings.Builder
	b.WriteString("invalid config:")
	for _, p := range e.Problems {
		b.WriteString("\n  ")
		b.WriteString(p.Path)
		b.WriteString(": ")
		b.WriteString(p.Message)
	}
	return b.String()
}

type problems []Problem

func (p *problems) add(path, msg string) { *p = append(*p, Problem{path, msg}) }

func (p problems) err() error {
	if len(p) == 0 {
		return nil
	}
	return &ValidationError{Problems: p}
}
