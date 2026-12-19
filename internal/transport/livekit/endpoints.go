package livekit

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"strings"

	"drkr.io/sorana/internal/redact"
)

// Purpose says what Sorana uses an Endpoint for.
type Purpose int

const (
	// Publish endpoints carry Sorana's audio.
	Publish Purpose = iota + 1
	// Subscribe endpoints carry the Participants' audio.
	Subscribe
)

// Endpoint is one Join descriptor endpoint: a LiveKit SFU URL and an access
// token for it.
type Endpoint struct {
	URL string
	// Token is a LiveKit access token. Secret: never logged.
	Token   string
	Purpose Purpose
}

// String prints the endpoint without its token, and its URL without user
// info or query.
func (e Endpoint) String() string {
	return fmt.Sprintf("Endpoint{url: %s, token: %s, purpose: %d}", redact.URL(e.URL), redact.Placeholder, e.Purpose)
}

// Format prints String for every verb, so %+v and %#v are redacted too.
func (e Endpoint) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte(e.String())) }

// LogValue logs the endpoint without its token.
func (e Endpoint) LogValue() slog.Value {
	return slog.GroupValue(slog.String("url", redact.URL(e.URL)), slog.String("token", redact.Placeholder), slog.Int("purpose", int(e.Purpose)))
}

// connSpec is one LiveKit connection: every endpoint on one SFU and room,
// merged, because one identity may hold only one connection per room.
type connSpec struct {
	url, token         string
	publish, subscribe bool
}

// tokenClaims are the access-token claims the transport reads. The SFU
// verifies the token; these are only used to plan connections.
type tokenClaims struct {
	Sub   string `json:"sub"`
	Video struct {
		Room string `json:"room"`
	} `json:"video"`
}

// parseToken reads the claims of a LiveKit access token without verifying it.
func parseToken(token string) (tokenClaims, error) {
	var c tokenClaims
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return c, errors.New("not a JWT")
	}
	// Decoding errors are not wrapped: they quote bytes of the token.
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return c, errors.New("JWT payload is not base64url")
	}
	if err := json.Unmarshal(payload, &c); err != nil {
		return c, errors.New("JWT payload is not a JSON claims object")
	}
	if c.Sub == "" {
		return c, errors.New("token names no identity")
	}
	return c, nil
}

// sfuKey identifies an SFU by URL: http and ws are one scheme, as are https
// and wss, default ports are explicit, and host case and a trailing slash do
// not matter.
func sfuKey(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		// A *url.Error quotes the URL, which may carry a credential.
		return "", errors.New("not a URL")
	}
	if u.Host == "" {
		return "", errors.New("no host")
	}
	var scheme, port string
	switch strings.ToLower(u.Scheme) {
	case "ws", "http":
		scheme, port = "ws", "80"
	case "wss", "https":
		scheme, port = "wss", "443"
	default:
		return "", fmt.Errorf("scheme %q is not a LiveKit URL", u.Scheme)
	}
	if p := u.Port(); p != "" {
		port = p
	}
	return scheme + "://" + net.JoinHostPort(strings.ToLower(u.Hostname()), port) + strings.TrimRight(u.Path, "/"), nil
}

// plan merges endpoints into connections, in first-seen order, and returns
// the one participant identity every token must carry. Endpoints on the same
// SFU and room share a connection and the first one's token.
func plan(eps []Endpoint) ([]connSpec, string, error) {
	if len(eps) == 0 {
		return nil, "", errors.New("livekit: no endpoints")
	}
	var (
		specs    []connSpec
		identity string
		byKey    = map[string]int{}
	)
	for i, ep := range eps {
		sfu, err := sfuKey(ep.URL)
		if err != nil {
			return nil, "", fmt.Errorf("livekit: endpoint %d url: %w", i, err)
		}
		c, err := parseToken(ep.Token)
		if err != nil {
			return nil, "", fmt.Errorf("livekit: endpoint %d credentials: %w", i, err)
		}
		switch {
		case identity == "":
			identity = c.Sub
		case c.Sub != identity:
			return nil, "", fmt.Errorf("livekit: endpoint %d names a different identity than endpoint 0", i)
		}
		key := sfu + "\x00" + c.Video.Room
		j, ok := byKey[key]
		if !ok {
			j = len(specs)
			byKey[key] = j
			specs = append(specs, connSpec{url: ep.URL, token: ep.Token})
		}
		switch ep.Purpose {
		case Publish:
			specs[j].publish = true
		case Subscribe:
			specs[j].subscribe = true
		default:
			return nil, "", fmt.Errorf("livekit: endpoint %d has no purpose", i)
		}
	}
	return specs, identity, nil
}
