package transcribe

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"drkr.io/sorana/audio"
	"drkr.io/sorana/provider"
)

// recordingBatch answers each request with replies[n], recording its
// length and prompt.
type recordingBatch struct {
	mu      sync.Mutex
	lens    []int
	prompts []string
	replies []string
	errs    []error
}

func (r *recordingBatch) Transcribe(_ context.Context, req BatchRequest) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := len(r.lens)
	r.lens = append(r.lens, len(req.PCM))
	r.prompts = append(r.prompts, req.Prompt)
	if n < len(r.errs) && r.errs[n] != nil {
		return "", r.errs[n]
	}
	return r.replies[n], nil
}

func transcribe(t *testing.T, b *recordingBatch, o BatchOptions, segments ...[]int) []provider.Transcript {
	t.Helper()
	got := make(chan provider.Transcript, len(segments))
	st, err := FromBatch(b, o).Open(context.Background(), func(tr provider.Transcript) { got <- tr })
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	var out []provider.Transcript
	for i, frames := range segments {
		for _, n := range frames {
			if err := st.Write(make(audio.Frame, n)); err != nil {
				t.Fatal(err)
			}
		}
		if err := st.Commit(i); err != nil {
			t.Fatal(err)
		}
		select {
		case tr := <-got:
			out = append(out, tr)
		case <-time.After(5 * time.Second):
			t.Fatalf("segment %d not transcribed", i)
		}
	}
	return out
}

func TestBatchForceCut(t *testing.T) {
	b := &recordingBatch{replies: []string{"one", "two", "three"}}
	// 1 s cut: 2.5 s of speech without a pause goes out as 1 s, 1 s and
	// the 0.5 s left at the commit.
	sec := audio.InRate
	got := transcribe(t, b, BatchOptions{MaxSegment: time.Second}, []int{sec / 2, sec / 2, sec / 2, sec / 2, sec / 2})
	if len(got) != 1 || got[0].Text != "one two three" || got[0].Err != nil {
		t.Fatalf("transcripts %+v", got)
	}
	if want := []int{sec, sec, sec / 2}; len(b.lens) != 3 || b.lens[0] != want[0] || b.lens[1] != want[1] || b.lens[2] != want[2] {
		t.Fatalf("requests of %v samples, want %v", b.lens, want)
	}
	if b.prompts[1] != "one" || b.prompts[2] != "one two" {
		t.Fatalf("prompts %q", b.prompts)
	}
}

func TestBatchForceCutAtCommit(t *testing.T) {
	b := &recordingBatch{replies: []string{"one", "two"}}
	sec := audio.InRate
	got := transcribe(t, b, BatchOptions{MaxSegment: time.Second}, []int{sec}, []int{sec / 2})
	if len(got) != 2 || got[0].Text != "one" || got[1].Text != "two" {
		t.Fatalf("transcripts %+v", got)
	}
	if len(b.lens) != 2 {
		t.Fatalf("requests of %v samples: a fully cut segment was sent again", b.lens)
	}
}

func TestBatchPieceFails(t *testing.T) {
	boom := errors.New("boom")
	b := &recordingBatch{replies: []string{"", "two"}, errs: []error{boom}}
	sec := audio.InRate
	got := transcribe(t, b, BatchOptions{MaxSegment: time.Second}, []int{sec, sec / 2})
	if len(got) != 1 || got[0].Text != "two" || !errors.Is(got[0].Err, boom) {
		t.Fatalf("transcripts %+v: want the error and the text that was transcribed", got)
	}
}

func TestBatchPromptIsBounded(t *testing.T) {
	long := strings.Repeat("word ", 200)
	b := &recordingBatch{replies: []string{long, "end"}}
	transcribe(t, b, BatchOptions{}, []int{160}, []int{160})
	p := b.prompts[1]
	if n := len([]rune(p)); n > MaxPromptRunes || n < MaxPromptRunes-5 || strings.HasPrefix(p, "ord") {
		t.Fatalf("prompt of %d code points: %q...", n, p[:min(len(p), 12)])
	}
}
