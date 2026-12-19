package config

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"go.yaml.in/yaml/v3"

	"drkr.io/sorana/internal/redact"
)

// SecretRef points at a secret held in an environment variable or a file.
// Exactly one of Env and File is set. Config never holds a secret's value:
// an inline value is discarded on load and reported by validation.
type SecretRef struct {
	// Env names the environment variable holding the secret.
	Env string
	// File is the absolute path of a file holding the secret. One trailing
	// newline is stripped.
	File string

	inline bool
}

// UnmarshalYAML accepts a {env: NAME} or {file: PATH} mapping. A scalar is
// an inline secret: its value is dropped here and rejected by validation,
// so it can never reach a dump or an error message.
func (r *SecretRef) UnmarshalYAML(n *yaml.Node) error {
	*r = SecretRef{}
	if n.Kind != yaml.MappingNode {
		r.inline = true
		return nil
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		var dst *string
		switch k.Value {
		case "env":
			dst = &r.Env
		case "file":
			dst = &r.File
		default:
			return fmt.Errorf("line %d: field %s not found in secret reference (want env or file)", k.Line, k.Value)
		}
		if v.Kind != yaml.ScalarNode {
			return fmt.Errorf("line %d: secret reference %s must be a string", v.Line, k.Value)
		}
		*dst = v.Value
	}
	return nil
}

// MarshalYAML renders the reference, never the value it points at.
func (r SecretRef) MarshalYAML() (any, error) {
	n := &yaml.Node{Kind: yaml.MappingNode, Style: yaml.FlowStyle, LineComment: "value redacted"}
	add := func(k, v string) {
		n.Content = append(n.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Value: k},
			&yaml.Node{Kind: yaml.ScalarNode, Value: v})
	}
	if r.Env != "" {
		add("env", r.Env)
	}
	if r.File != "" {
		add("file", r.File)
	}
	return n, nil
}

func (r SecretRef) validate(path string, p *problems) {
	switch {
	case r.inline:
		p.add(path, "inline secrets are not allowed; reference an environment variable ({env: NAME}) or a file ({file: /path})")
	case r.Env != "" && r.File != "":
		p.add(path, "set exactly one of env and file")
	case r.Env == "" && r.File == "":
		p.add(path, "set one of env and file")
	case r.File != "" && !filepath.IsAbs(r.File):
		p.add(path+".file", fmt.Sprintf("%q is not an absolute path", r.File))
	}
}

// Resolve reads the secret.
func (r SecretRef) Resolve() (Secret, error) {
	if r.Env != "" {
		v, ok := os.LookupEnv(r.Env)
		if !ok || v == "" {
			return Secret{}, fmt.Errorf("environment variable %s is not set", r.Env)
		}
		return Secret{v}, nil
	}
	if r.File == "" {
		return Secret{}, errors.New("empty secret reference")
	}
	b, err := os.ReadFile(r.File)
	if err != nil {
		return Secret{}, fmt.Errorf("read secret file: %w", err)
	}
	v := strings.TrimSuffix(strings.TrimSuffix(string(b), "\n"), "\r")
	if v == "" {
		return Secret{}, fmt.Errorf("secret file %s is empty", r.File)
	}
	return Secret{v}, nil
}

// Redacted is what a Secret prints as.
const Redacted = redact.Placeholder

// Secret is a resolved secret value. Every way of printing, logging or
// marshalling it yields Redacted; only Reveal returns the value.
type Secret struct {
	v string
}

// Reveal returns the secret value, for handing to a provider client.
func (s Secret) Reveal() string { return s.v }

// String returns Redacted.
func (Secret) String() string { return Redacted }

// GoString returns Redacted, so %#v does not expose the value.
func (Secret) GoString() string { return Redacted }

// Format prints Redacted for every verb.
func (Secret) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte(Redacted)) }

// LogValue returns Redacted.
func (Secret) LogValue() slog.Value { return slog.StringValue(Redacted) }

// MarshalText returns Redacted, which also covers JSON.
func (Secret) MarshalText() ([]byte, error) { return []byte(Redacted), nil }

// MarshalYAML returns Redacted.
func (Secret) MarshalYAML() (any, error) { return Redacted, nil }
