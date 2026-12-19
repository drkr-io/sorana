package livekit

import (
	"reflect"
	"testing"
)

func TestPlanMergesEndpointsOnOneSFU(t *testing.T) {
	a := testToken("sorana", "call")
	a2 := testToken("sorana", "call") + "x" // another token, same identity and room
	other := testToken("sorana", "other-room")
	tests := []struct {
		name string
		eps  []Endpoint
		want []connSpec
	}{{
		name: "one SFU for both purposes, URL spelled differently",
		eps: []Endpoint{
			{URL: "wss://SFU.example.org/", Token: a, Purpose: Publish},
			{URL: "https://sfu.example.org:443", Token: a2, Purpose: Subscribe},
		},
		want: []connSpec{{url: "wss://SFU.example.org/", token: a, publish: true, subscribe: true}},
	}, {
		name: "two SFUs",
		eps: []Endpoint{
			{URL: "wss://a.example.org", Token: a, Purpose: Publish},
			{URL: "wss://b.example.org", Token: a, Purpose: Subscribe},
		},
		want: []connSpec{
			{url: "wss://a.example.org", token: a, publish: true},
			{url: "wss://b.example.org", token: a, subscribe: true},
		},
	}, {
		name: "same host, other port",
		eps: []Endpoint{
			{URL: "ws://127.0.0.1:7880", Token: a, Purpose: Publish},
			{URL: "ws://127.0.0.1:7890", Token: a, Purpose: Subscribe},
			{URL: "http://127.0.0.1:7880", Token: a, Purpose: Subscribe},
		},
		want: []connSpec{
			{url: "ws://127.0.0.1:7880", token: a, publish: true, subscribe: true},
			{url: "ws://127.0.0.1:7890", token: a, subscribe: true},
		},
	}, {
		name: "same SFU, other room",
		eps: []Endpoint{
			{URL: "wss://sfu.example.org", Token: a, Purpose: Publish},
			{URL: "wss://sfu.example.org", Token: other, Purpose: Subscribe},
		},
		want: []connSpec{
			{url: "wss://sfu.example.org", token: a, publish: true},
			{url: "wss://sfu.example.org", token: other, subscribe: true},
		},
	}, {
		name: "insecure and secure are different SFUs",
		eps: []Endpoint{
			{URL: "ws://sfu.example.org", Token: a, Purpose: Publish},
			{URL: "wss://sfu.example.org", Token: a, Purpose: Subscribe},
		},
		want: []connSpec{
			{url: "ws://sfu.example.org", token: a, publish: true},
			{url: "wss://sfu.example.org", token: a, subscribe: true},
		},
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, identity, err := plan(tt.eps)
			if err != nil {
				t.Fatal(err)
			}
			if identity != "sorana" {
				t.Errorf("identity %q, want sorana", identity)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("plan =\n%+v\nwant\n%+v", got, tt.want)
			}
		})
	}
}

func TestPlanRejects(t *testing.T) {
	tok := testToken("sorana", "call")
	for name, eps := range map[string][]Endpoint{
		"no endpoints":      nil,
		"two identities":    {{URL: "wss://a.example.org", Token: tok, Purpose: Publish}, {URL: "wss://b.example.org", Token: testToken("other", "call"), Purpose: Subscribe}},
		"not a token":       {{URL: "wss://a.example.org", Token: "secret", Purpose: Publish}},
		"token without sub": {{URL: "wss://a.example.org", Token: testToken("", "call"), Purpose: Publish}},
		"no purpose":        {{URL: "wss://a.example.org", Token: tok}},
		"not a LiveKit URL": {{URL: "sip://a.example.org", Token: tok, Purpose: Publish}},
		"no host":           {{URL: "wss:///path", Token: tok, Purpose: Publish}},
	} {
		if _, _, err := plan(eps); err == nil {
			t.Errorf("%s: plan accepted it", name)
		}
	}
}
