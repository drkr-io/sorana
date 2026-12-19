package redact_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	soranav1 "drkr.io/sorana/api/sorana/v1"
	"drkr.io/sorana/internal/redact"
)

func TestProtoRedactsSecretsAndText(t *testing.T) {
	const (
		token = "lk-token-7f3a"
		key   = "media-key-9c1d"
		text  = "my card number is 4111"
	)
	attach := &soranav1.AttachRequest{JoinDescriptor: &soranav1.JoinDescriptor{
		Endpoints: []*soranav1.Endpoint{{Url: "wss://sfu.example.org", Credentials: token}},
		Keys:      []*soranav1.MediaKey{{Index: 3, Key: []byte(key)}},
	}}
	transcript := &soranav1.EngineMessage{SessionId: "s1", Payload: &soranav1.EngineMessage_TurnTranscript{
		TurnTranscript: &soranav1.TurnTranscript{TurnId: "t1", Text: text, Committed: true},
	}}
	for _, c := range []struct {
		m      fmt.Stringer
		secret string
		keep   []string
	}{
		{redact.Proto(attach), token, []string{"sfu.example.org", "index:3", redact.Placeholder}},
		{redact.Proto(attach), key, nil},
		{redact.Proto(transcript), text, []string{"t1", "committed:true", redact.Placeholder}},
	} {
		for _, out := range []string{c.m.String(), fmt.Sprint(c.m), fmt.Sprintf("%+v", c.m), fmt.Sprintf("%#v", c.m)} {
			if strings.Contains(out, c.secret) {
				t.Errorf("%q leaks %q", out, c.secret)
			}
			for _, k := range c.keep {
				if !strings.Contains(strings.ReplaceAll(out, " ", ""), strings.ReplaceAll(k, " ", "")) {
					t.Errorf("%q lacks %q", out, k)
				}
			}
		}
	}
	// The original is untouched.
	if attach.GetJoinDescriptor().GetEndpoints()[0].GetCredentials() != token || transcript.GetTurnTranscript().GetText() != text {
		t.Error("Proto changed the message it prints")
	}
}

func TestURL(t *testing.T) {
	for raw, want := range map[string]string{
		"https://user:pw@api.example.org/v1?api_key=sk#frag": "https://api.example.org/v1",
		"wss://tts.example.org:8443/ws":                      "wss://tts.example.org:8443/ws",
		"not a url":                                          redact.Placeholder,
		"://x":                                               redact.Placeholder,
	} {
		if got := redact.URL(raw); got != want {
			t.Errorf("URL(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestPanic(t *testing.T) {
	const text = "the caller said hello"
	for _, r := range []any{text, errors.New(text), fmt.Sprintf("bad turn %q", text)} {
		if got := redact.Panic(r); strings.Contains(got, text) {
			t.Errorf("Panic(%T) = %q leaks the value", r, got)
		}
	}
	var got string
	func() {
		defer func() { got = redact.Panic(recover()) }()
		var s []int
		_ = s[len(text)]
	}()
	if !strings.Contains(got, "index out of range") {
		t.Errorf("runtime error described as %q, want its message", got)
	}
}
