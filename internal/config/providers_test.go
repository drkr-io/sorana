package config_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"drkr.io/sorana/internal/config"
)

const failover = `
socket:
  path: /run/user/1000/sorana/agent.sock
agent: hermes
principals:
  - name: hermes
    unix_uid: 1000
    scopes: [agent]
providers:
  cooldown: 30s
  asr:
    kind: openai
    base_url: https://api.openai.com/v1
    model: whisper-1
    api_key: {env: OPENAI_API_KEY}
    max_segment: 20s
    failover:
      - kind: openai
        name: local
        base_url: http://127.0.0.1:8000/v1
        model: small
  tts:
    kind: fake
    sample_rate: 24000
    failover:
      - kind: fake
        name: backup
        sample_rate: 16000
`

func TestFailoverConfig(t *testing.T) {
	c, err := config.Parse([]byte(failover))
	if err != nil {
		t.Fatal(err)
	}
	ps := c.Providers
	if ps.Cooldown != 30*time.Second || ps.ASR.MaxSegment != 20*time.Second {
		t.Fatalf("cooldown %v, max_segment %v", ps.Cooldown, ps.ASR.MaxSegment)
	}
	if len(ps.ASR.Failover) != 1 || ps.ASR.Failover[0].ProviderName() != "local" || ps.ASR.ProviderName() != "openai" {
		t.Fatalf("asr failover %+v", ps.ASR.Failover)
	}
	if len(ps.TTS.Failover) != 1 || ps.TTS.Failover[0].SampleRate != 16000 {
		t.Fatalf("tts failover %+v", ps.TTS.Failover)
	}
}

func TestInvalidFailover(t *testing.T) {
	for _, tc := range []struct {
		name, old, new string
		want           []string
	}{
		{
			name: "paid failover",
			old:  "        name: local\n", new: "        name: local\n        paid: true\n",
			want: []string{"providers.asr.failover[0].paid: a paid provider is never a failover target"},
		},
		{
			name: "duplicate name",
			old:  "        name: backup\n", new: "",
			want: []string{`providers.tts.failover[0].name: duplicate provider name "fake"`},
		},
		{
			name: "nested failover",
			old:  "        sample_rate: 16000\n", new: "        sample_rate: 16000\n        failover: [{kind: fake, name: x, sample_rate: 16000}]\n",
			want: []string{"providers.tts.failover[0].failover: set failover on the primary only"},
		},
		{
			name: "failover max_segment",
			old:  "        model: small\n", new: "        model: small\n        max_segment: 10s\n",
			want: []string{"providers.asr.failover[0].max_segment: set it on the primary only"},
		},
		{
			name: "max_segment out of range",
			old:  "max_segment: 20s", new: "max_segment: 500ms",
			want: []string{"providers.asr.max_segment: 500ms; use 1s to 5m0s"},
		},
		{
			name: "negative cooldown",
			old:  "cooldown: 30s", new: "cooldown: -1s",
			want: []string{"providers.cooldown: must not be negative"},
		},
		{
			name: "script on a real provider",
			old:  "        model: small\n", new: "        model: small\n        script: [hello]\n",
			want: []string{"providers.asr.failover[0].script: only a fake provider takes a script"},
		},
		{
			name: "failover without model",
			old:  "        model: small\n", new: "",
			want: []string{"providers.asr.failover[0].model: required"},
		},
		{
			name: "failover base_url scheme",
			old:  "http://127.0.0.1:8000/v1", new: "ftp://127.0.0.1/v1",
			want: []string{"providers.asr.failover[0].base_url"},
		},
		{
			name: "failover rate",
			old:  "sample_rate: 16000", new: "sample_rate: 11025",
			want: []string{"providers.tts.failover[0].sample_rate: 11025 Hz is not supported"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := strings.Replace(failover, tc.old, tc.new, 1)
			if src == failover {
				t.Fatalf("replacement %q did not apply", tc.old)
			}
			_, err := config.Parse([]byte(src))
			var ve *config.ValidationError
			if !errors.As(err, &ve) {
				t.Fatalf("err = %v, want a *ValidationError", err)
			}
			if len(ve.Problems) != len(tc.want) {
				t.Errorf("got %d problems, want %d:\n%v", len(ve.Problems), len(tc.want), err)
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error lacks %q:\n%v", w, err)
				}
			}
		})
	}
}
