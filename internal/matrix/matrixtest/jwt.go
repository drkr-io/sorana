package matrixtest

import (
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
)

// JWTService is a fake LiveKit JWT service (lk-jwt-service) over TLS: it
// answers /get_token and, unless Legacy, /sfu/get, with the SFU URL and
// a token naming the requesting member.
type JWTService struct {
	*httptest.Server
	// SFU is the LiveKit URL the service hands out.
	SFU string

	mu       sync.Mutex
	legacy   bool
	requests []JWTRequest
}

// JWTRequest is one token request.
type JWTRequest struct {
	Path string
	Body map[string]any
}

// NewJWTService starts a fake JWT service handing out sfu, closed when
// the test ends.
func NewJWTService(t testing.TB, sfu string) *JWTService {
	s := &JWTService{SFU: sfu}
	s.Server = httptest.NewTLSServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	return s
}

// RootCAs trusts the service's certificate.
func (s *JWTService) RootCAs() *x509.CertPool {
	pool := x509.NewCertPool()
	pool.AddCert(s.Certificate())
	return pool
}

// SetLegacy makes the service an older one without /get_token.
func (s *JWTService) SetLegacy(legacy bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.legacy = legacy
}

// Requests lists the token requests, in order.
func (s *JWTService) Requests() []JWTRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

func (s *JWTService) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var body map[string]any
	if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&body) != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	path := strings.TrimSuffix(r.URL.Path, "/")
	var who any
	switch {
	case path == "/get_token" && !s.legacy:
		member, _ := body["member"].(map[string]any)
		who = member["id"]
	case path == "/sfu/get":
		who = body["device_id"]
	default:
		http.NotFound(w, r)
		return
	}
	s.requests = append(s.requests, JWTRequest{Path: path, Body: body})
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"url": s.SFU, "jwt": fmt.Sprintf("service-jwt-%v", who)})
}
