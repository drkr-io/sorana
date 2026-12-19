package reaction

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"drkr.io/sorana/audio"
	"drkr.io/sorana/expression"
	"drkr.io/sorana/provider"
)

// marked returns one frame whose first sample identifies the asset.
func marked(v int16) []int16 {
	pcm := make([]int16, audio.OutFrameSamples)
	pcm[0] = v
	return pcm
}

func TestPick(t *testing.T) {
	l := NewLibrary()
	l.Add("laugh", Asset{Band: Low, PCM: marked(1)})
	l.Add("laugh", Asset{Band: High, PCM: marked(3)})
	l.Add("laugh", Asset{Language: "sk", Band: Mid, PCM: marked(4)})
	l.Add(NoticeGoodbye, Asset{PCM: marked(9)})
	cases := []struct {
		name      string
		language  string
		intensity float32
		want      int16
	}{
		{"low band", "en", 0.1, 1},
		{"high band", "en", 0.9, 3},
		{"mid is a tie between low and high: the lower wins", "en", 0.5, 1},
		{"the language's own variant wins over neutral ones", "sk-SK", 0.9, 4},
	}
	for _, c := range cases {
		pcm, ok := l.Pick("laugh", c.language, c.intensity)
		if !ok || pcm[0] != c.want {
			t.Errorf("%s: Pick = %v, %t; want asset %d", c.name, pcm[:1], ok, c.want)
		}
	}
	if _, ok := l.Pick("gasp", "en", 0.5); ok {
		t.Error("Pick of an unknown kind succeeded")
	}
	if got := l.Kinds("en"); len(got) != 1 || got[0] != "laugh" {
		t.Errorf("Kinds = %v, want [laugh]: notices are not Reactions", got)
	}
}

// countingTTS synthesises 1.5 frames of a constant per text and counts
// syntheses.
type countingTTS struct {
	n    int
	fail bool
}

func (c *countingTTS) Open(_ context.Context, sink func(provider.Synthesis)) (provider.SynthesisStream, error) {
	c.n++
	return &countingStream{sink: sink, fail: c.fail}, nil
}

type countingStream struct {
	sink func(provider.Synthesis)
	fail bool
}

func (s *countingStream) Write(string, []expression.Placement) (int, error) { return 0, nil }

func (s *countingStream) Close() error {
	if s.fail {
		s.sink(provider.Synthesis{Final: true, Err: errors.New("down")})
		return nil
	}
	pcm := make([]int16, audio.OutFrameSamples*3/2)
	for i := range pcm {
		pcm[i] = 7
	}
	s.sink(provider.Synthesis{PCM: pcm, Final: true})
	return nil
}

func TestLoadCachesSynthesis(t *testing.T) {
	dir := t.TempDir()
	kinds := []Kind{{ID: "mhm", Variants: []Variant{{Text: "mhm"}}}}
	tts := &countingTTS{}
	o := Options{TTS: tts, Provider: "p", Voice: "v", CacheDir: dir}
	for range 2 {
		l, err := Load(t.Context(), kinds, o)
		if err != nil {
			t.Fatal(err)
		}
		pcm, ok := l.Pick("mhm", "en", 0)
		if !ok || len(pcm) != 2*audio.OutFrameSamples || pcm[0] != 7 || pcm[len(pcm)-1] != 0 {
			t.Fatalf("Pick = %d samples, %t; want the synthesis padded to 2 frames", len(pcm), ok)
		}
	}
	if tts.n != 1 {
		t.Errorf("synthesised %d times, want once: the second load reads the cache", tts.n)
	}
	o.Voice = "other"
	if _, err := Load(t.Context(), kinds, o); err != nil || tts.n != 2 {
		t.Errorf("another voice: err %v, %d syntheses; want a fresh synthesis", err, tts.n)
	}
}

func TestLoadFallsBackToFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mhm.wav")
	if err := os.WriteFile(path, wav(16000, make([]int16, 320)), 0o600); err != nil {
		t.Fatal(err)
	}
	kinds := []Kind{
		{ID: "mhm", Variants: []Variant{{Text: "mhm", File: path}}},
		{ID: "gasp", Variants: []Variant{{Text: "gasp"}}},
	}
	l, err := Load(t.Context(), kinds, Options{TTS: &countingTTS{fail: true}})
	if err == nil {
		t.Error("Load reported no error for the variant with neither synthesis nor file")
	}
	if pcm, ok := l.Pick("mhm", "", 0); !ok || len(pcm) != audio.OutFrameSamples {
		t.Errorf("mhm: %d samples, %t; want the file's 20 ms at 48 kHz", len(pcm), ok)
	}
	if _, ok := l.Pick("gasp", "", 0); ok {
		t.Error("gasp loaded without audio")
	}
}

func TestParseWAV(t *testing.T) {
	src := make([]int16, 1600) // 100 ms at 16 kHz: a 1 kHz square wave
	for i := range src {
		src[i] = 8000
		if i/8%2 == 1 {
			src[i] = -8000
		}
	}
	pcm, err := ParseWAV(wav(16000, src))
	if err != nil {
		t.Fatal(err)
	}
	if len(pcm) != 3*len(src) {
		t.Fatalf("%d samples, want %d", len(pcm), 3*len(src))
	}
	// The resampler's delay is compensated: the first half-period is
	// positive and the second negative.
	if pcm[12] <= 0 || pcm[36] >= 0 {
		t.Errorf("samples 12 and 36 = %d, %d; want the wave in phase", pcm[12], pcm[36])
	}
	if _, err := ParseWAV(wav(44100, src)); err == nil {
		t.Error("44.1 kHz accepted")
	}
	if _, err := ParseWAV([]byte("RIFF....WAVE")); err == nil {
		t.Error("a WAV without chunks accepted")
	}
}

// wav encodes 16-bit mono PCM.
func wav(rate int, pcm []int16) []byte {
	le := binary.LittleEndian
	b := []byte("RIFF\x00\x00\x00\x00WAVEfmt ")
	b = le.AppendUint32(b, 16)
	b = le.AppendUint16(b, 1)
	b = le.AppendUint16(b, 1)
	b = le.AppendUint32(b, uint32(rate))
	b = le.AppendUint32(b, uint32(rate*2))
	b = le.AppendUint16(b, 2)
	b = le.AppendUint16(b, 16)
	b = append(b, "data"...)
	b = le.AppendUint32(b, uint32(2*len(pcm)))
	for _, s := range pcm {
		b = le.AppendUint16(b, uint16(s))
	}
	le.PutUint32(b[4:], uint32(len(b)-8))
	return b
}
