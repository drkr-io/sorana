package main

import (
	"slices"
	"strings"
	"testing"
	"time"

	"drkr.io/sorana/internal/telemetry"
	"drkr.io/sorana/internal/testsupport/replay"
)

func conversationLatencies(t *testing.T, slow time.Duration) latencies {
	t.Helper()
	l, err := measure(func(tel *telemetry.Telemetry) error {
		c := replay.Conversation(2 * time.Minute)
		c.ASRLatency += slow
		c.AgentLatency += slow
		c.TTS.FirstAudio += slow
		c.Telemetry = tel
		_, err := c.Run()
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// Slower providers and Agent lengthen the response latency but not the
// latency the engine adds.
func TestBenchSubtractsProviderLatency(t *testing.T) {
	fast := conversationLatencies(t, 0)
	slow := conversationLatencies(t, 100*time.Millisecond)
	if len(fast.total) < 10 || len(fast.total) != len(slow.total) {
		t.Fatalf("answered Turns: %d fast, %d slow; want the same, at least 10", len(fast.total), len(slow.total))
	}
	for i := range fast.total {
		if got, want := slow.total[i]-fast.total[i], 300*time.Millisecond; got != want {
			t.Errorf("Turn %d: response latency grew by %v, want %v", i, got, want)
		}
	}
	if !slices.Equal(fast.engine, slow.engine) {
		t.Errorf("engine-added latency changed with provider latency:\nfast %v\nslow %v", fast.engine, slow.engine)
	}
	// On the virtual clock the engine adds exactly the VAD stop.
	for i, d := range fast.engine {
		if d != 300*time.Millisecond {
			t.Errorf("Turn %d: engine added %v, want the 300ms VAD stop", i, d)
		}
	}
}

func TestBenchCommand(t *testing.T) {
	code, stdout, stderr := runCLI(t, "bench", "-duration", "1m")
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}
	for _, want := range []string{"replay scenarios", "1m0s conversation", "engine-added response", "p99", "interrupt to duck"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("output lacks %q:\n%s", want, stdout)
		}
	}
}
