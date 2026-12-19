// Package perr classifies ASR and TTS provider failures by what the
// reliability policy may do about them: retry once, cool the provider
// down, or give up.
package perr

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"unicode"
)

// Kind is a provider kind.
type Kind uint8

const (
	// ASR is a speech-to-text provider.
	ASR Kind = iota + 1
	// TTS is a text-to-speech provider.
	TTS
)

func (k Kind) String() string {
	switch k {
	case ASR:
		return "asr"
	case TTS:
		return "tts"
	}
	return fmt.Sprintf("Kind(%d)", uint8(k))
}

// Class sorts provider failures by what the reliability policy may do
// about them.
type Class uint8

const (
	// Transient is a connection failure or a 5xx: it may be retried once.
	Transient Class = iota + 1
	// RateLimited is a 429 or an exhausted quota: never retried; the
	// provider cools down.
	RateLimited
	// Rejected is any other 4xx, including bad credentials: never
	// retried.
	Rejected
	// Protocol is a response Sorana cannot use, such as an unsupported
	// content type or a malformed event.
	Protocol
	// Timeout is a request that missed its deadline: never retried.
	Timeout
	// Exhausted is a request never sent because the provider is cooling
	// down or its Session budget is spent.
	Exhausted
)

func (c Class) String() string {
	switch c {
	case Transient:
		return "transient"
	case RateLimited:
		return "rate-limited"
	case Rejected:
		return "rejected"
	case Protocol:
		return "protocol"
	case Timeout:
		return "timeout"
	case Exhausted:
		return "exhausted"
	}
	return fmt.Sprintf("Class(%d)", uint8(c))
}

// Error is a failed provider request. It never holds the audio, text or
// transcript involved: the provider's own error message is dropped,
// keeping only its short code.
type Error struct {
	Kind Kind
	// Provider names the adapter or configured provider, such as
	// "openai".
	Provider string
	Class    Class
	// Status is the HTTP or provider status code; 0 when there is none.
	Status int
	// Code is the provider's error code or type, such as
	// "insufficient_quota"; empty when it gave none.
	Code string
	// AfterAudio reports, for TTS, that some of the stream's audio was
	// already delivered when it failed.
	AfterAudio bool
	// Err is the underlying error, for connection failures.
	Err error
}

func (e *Error) Error() string {
	s := fmt.Sprintf("%s %s: %s", e.Kind, e.Provider, e.Class)
	if e.Status != 0 {
		s += fmt.Sprintf(" (status %d)", e.Status)
	}
	if e.Code != "" {
		s += ": " + e.Code
	}
	if e.Err != nil {
		s += ": " + e.Err.Error()
	}
	return s
}

func (e *Error) Unwrap() error { return e.Err }

// ClassOf returns the class of the *Error in err's chain, or 0 for none.
func ClassOf(err error) Class {
	var e *Error
	if errors.As(err, &e) {
		return e.Class
	}
	return 0
}

// IsClass reports whether err is an *Error of class c.
func IsClass(err error, c Class) bool {
	return err != nil && ClassOf(err) == c
}

// Exhausting reports whether err leaves its provider exhausted: rate
// limited, out of quota, cooling down or over its Session budget.
func Exhausting(err error) bool {
	c := ClassOf(err)
	return c == RateLimited || c == Exhausted
}

// StripURL returns err without the request URL a *url.Error in its chain
// would print, since a URL can carry a credential: the operation and the
// underlying cause are kept.
func StripURL(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return fmt.Errorf("%s: %w", ue.Op, StripURL(ue.Err))
	}
	return err
}

// quotaCodes are provider error codes that mean an exhausted quota
// whatever the status.
var quotaCodes = map[string]bool{
	"insufficient_quota":  true,
	"quota_exceeded":      true,
	"rate_limit_exceeded": true,
}

// Classify sorts a provider status and error code. A status below 400
// with no quota code is Protocol.
func Classify(status int, code string) Class {
	switch {
	case status == http.StatusTooManyRequests, status == http.StatusPaymentRequired, quotaCodes[code]:
		return RateLimited
	case status >= 500:
		return Transient
	case status >= 400:
		return Rejected
	}
	return Protocol
}

// StatusError builds the Error for a non-2xx HTTP response, reading at
// most 4 KiB of its body for an OpenAI-shaped error code.
func StatusError(kind Kind, provider string, resp *http.Response) *Error {
	var body struct {
		Error struct {
			Code json.RawMessage `json:"code"`
			Type string          `json:"type"`
		} `json:"error"`
	}
	var code string
	if b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<10)); err == nil && json.Unmarshal(b, &body) == nil {
		var s string
		if json.Unmarshal(body.Error.Code, &s) == nil && s != "" {
			code = s
		} else {
			code = body.Error.Type
		}
	}
	code = CleanCode(code)
	return &Error{Kind: kind, Provider: provider, Class: Classify(resp.StatusCode, code), Status: resp.StatusCode, Code: code}
}

// CleanCode keeps a provider code only if it is short and identifier
// shaped, so free text never reaches an error message.
func CleanCode(code string) string {
	if len(code) > 64 {
		return ""
	}
	for _, r := range code {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' && r != '-' && r != '.' {
			return ""
		}
	}
	return code
}
