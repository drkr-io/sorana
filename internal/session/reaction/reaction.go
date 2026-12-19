// Package reaction holds the assets of Reactions and local notices: short
// sounds that never take the Floor. Kinds are config-defined IDs, each with
// asset variants per language, voice and intensity band. A variant is a
// pre-recorded WAV file or plain text synthesised once by the configured
// TTS and cached on disk, keyed by provider, voice and text. When synthesis
// fails the variant falls back to its file, or is unavailable.
package reaction

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"drkr.io/sorana/audio"
	"drkr.io/sorana/internal/dsp"
	"drkr.io/sorana/provider"
)

// Local notice kinds. They are configured like Reaction kinds but are
// played by the engine, never requested by the Agent.
const (
	NoticeReconnecting = "notice.reconnecting"
	NoticeGoodbye      = "notice.goodbye"
	NoticeSorry        = "notice.sorry"
	// NoticeGreeting is the optional AI-disclosure greeting at Session
	// start.
	NoticeGreeting = "notice.greeting"
)

// noticePrefix marks local notice kinds, which are not offered to the
// Agent.
const noticePrefix = "notice."

// Band is an intensity band.
type Band uint8

// Intensity bands: low below 0.33, mid from 0.33 to 0.66, high above.
const (
	Low Band = iota
	Mid
	High
)

func (b Band) String() string {
	switch b {
	case Low:
		return "low"
	case Mid:
		return "mid"
	case High:
		return "high"
	}
	return "unknown"
}

// BandOf returns the band an intensity selects.
func BandOf(intensity float32) Band {
	switch {
	case intensity < 0.33:
		return Low
	case intensity <= 0.66:
		return Mid
	default:
		return High
	}
}

// Kind is a config-defined Reaction or notice kind.
type Kind struct {
	ID       string
	Variants []Variant
}

// Variant is one asset of a Kind. Exactly one of File and Text is needed;
// with both, File is the fallback when synthesising Text fails.
type Variant struct {
	// Language is a BCP 47 tag matched on its primary subtag; empty
	// matches any language.
	Language string
	// Voice restricts the variant to one TTS voice; empty matches any.
	Voice string
	Band  Band
	// File is a WAV file: 16-bit PCM, mono, at 16, 24 or 48 kHz.
	File string
	// Text is plain text, without provider control syntax, synthesised
	// once by the configured TTS.
	Text string
}

// Asset is a loaded variant: 48 kHz PCM padded to whole 20 ms frames. Its
// PCM is shared and must not be modified.
type Asset struct {
	Language string
	Band     Band
	PCM      []int16
}

// Library holds the loaded assets of every kind, in config order. It is
// immutable once built and safe for concurrent use.
type Library struct {
	kinds []kindAssets
}

type kindAssets struct {
	id     string
	assets []Asset
}

// NewLibrary returns an empty Library; Add fills it.
func NewLibrary() *Library { return &Library{} }

// Add appends an asset to kind. The PCM is padded to whole frames. Call it
// only while building the Library.
func (l *Library) Add(kind string, a Asset) {
	a.PCM = padFrames(a.PCM)
	for i := range l.kinds {
		if l.kinds[i].id == kind {
			l.kinds[i].assets = append(l.kinds[i].assets, a)
			return
		}
	}
	l.kinds = append(l.kinds, kindAssets{id: kind, assets: []Asset{a}})
}

// Pick returns the asset of kind for language and intensity. Variants of
// the language's primary subtag are preferred over language-neutral ones.
// Intensity selects a band; without a variant in it, the nearest band is
// used, the lower one on a tie. Within a band the first variant wins.
func (l *Library) Pick(kind, language string, intensity float32) ([]int16, bool) {
	if l == nil {
		return nil, false
	}
	var k *kindAssets
	for i := range l.kinds {
		if l.kinds[i].id == kind {
			k = &l.kinds[i]
			break
		}
	}
	if k == nil {
		return nil, false
	}
	lang := primary(language)
	exact := false
	for _, a := range k.assets {
		if a.Language != "" && primary(a.Language) == lang {
			exact = true
			break
		}
	}
	want := int(BandOf(intensity))
	best, bestDist := -1, 0
	for i, a := range k.assets {
		switch {
		case exact && primary(a.Language) != lang:
			continue
		case !exact && a.Language != "":
			continue
		}
		d := int(a.Band) - want
		if d < 0 {
			d = -d*2 - 1 // lower band wins a tie: distance 1 below beats 1 above
		} else {
			d *= 2
		}
		if best < 0 || d < bestDist {
			best, bestDist = i, d
		}
	}
	if best < 0 {
		return nil, false
	}
	return k.assets[best].PCM, true
}

// Kinds returns the Reaction kinds with an asset for language, in config
// order. Local notice kinds are left out.
func (l *Library) Kinds(language string) []string {
	if l == nil {
		return nil
	}
	var out []string
	for _, k := range l.kinds {
		if strings.HasPrefix(k.id, noticePrefix) {
			continue
		}
		if _, ok := l.Pick(k.id, language, 0); ok {
			out = append(out, k.id)
		}
	}
	return out
}

// Options configure Load.
type Options struct {
	// TTS synthesises text variants; nil makes them fall back to their
	// file.
	TTS provider.Synthesizer
	// Provider and Voice identify the TTS in the cache key; Voice also
	// selects variants.
	Provider, Voice string
	// CacheDir holds synthesised assets; empty disables the cache.
	CacheDir string
}

// Load builds the Library for kinds. Variants that cannot be loaded are
// left out and reported in the returned error, which is not fatal: the
// Library holds every variant that did load. ctx bounds synthesis.
func Load(ctx context.Context, kinds []Kind, o Options) (*Library, error) {
	l := NewLibrary()
	var errs []error
	for _, k := range kinds {
		for i, v := range k.Variants {
			if v.Voice != "" && v.Voice != o.Voice {
				continue
			}
			pcm, err := load(ctx, v, o)
			if err != nil {
				errs = append(errs, fmt.Errorf("reaction %s variant %d unavailable: %w", k.ID, i, err))
				continue
			}
			l.Add(k.ID, Asset{Language: v.Language, Band: v.Band, PCM: pcm})
		}
	}
	return l, errors.Join(errs...)
}

func load(ctx context.Context, v Variant, o Options) ([]int16, error) {
	if v.Text == "" {
		if v.File == "" {
			return nil, errors.New("neither file nor text set")
		}
		return ReadWAV(v.File)
	}
	pcm, err := synthesised(ctx, v.Text, o)
	if err == nil {
		return pcm, nil
	}
	if v.File != "" {
		return ReadWAV(v.File)
	}
	return nil, err
}

// synthesised returns text's audio from the cache, or synthesises and
// caches it.
func synthesised(ctx context.Context, text string, o Options) ([]int16, error) {
	var path string
	if o.CacheDir != "" {
		h := sha256.Sum256([]byte(o.Provider + "\x00" + o.Voice + "\x00" + text))
		path = filepath.Join(o.CacheDir, hex.EncodeToString(h[:])+".pcm")
		if b, err := os.ReadFile(path); err == nil && len(b) > 0 && len(b)%2 == 0 {
			pcm := make([]int16, len(b)/2)
			for i := range pcm {
				pcm[i] = int16(binary.LittleEndian.Uint16(b[2*i:]))
			}
			return pcm, nil
		}
	}
	if o.TTS == nil {
		return nil, errors.New("no TTS to synthesise text")
	}
	pcm, err := synthesise(ctx, o.TTS, text)
	if err != nil {
		return nil, err
	}
	if path != "" {
		// A cache write failure costs a synthesis at the next start only.
		_ = writeCache(path, pcm)
	}
	return pcm, nil
}

func synthesise(ctx context.Context, tts provider.Synthesizer, text string) ([]int16, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	finish := func(err error) {
		select {
		case done <- err:
		default: // already finished
		}
	}
	var pcm []int16
	stream, err := tts.Open(ctx, func(s provider.Synthesis) {
		if s.Err != nil {
			finish(s.Err)
			return
		}
		pcm = append(pcm, s.PCM...)
		if s.Final {
			finish(nil)
		}
	})
	if err != nil {
		return nil, err
	}
	if _, err := stream.Write(text, nil); err != nil {
		return nil, err
	}
	if err := stream.Close(); err != nil {
		return nil, err
	}
	select {
	case err := <-done:
		if err != nil {
			return nil, err
		}
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if len(pcm) == 0 {
		return nil, errors.New("synthesis returned no audio")
	}
	return pcm, nil
}

func writeCache(path string, pcm []int16) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b := make([]byte, 2*len(pcm))
	for i, s := range pcm {
		binary.LittleEndian.PutUint16(b[2*i:], uint16(s))
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".reaction-*")
	if err != nil {
		return err
	}
	_, err = tmp.Write(b)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
	}
	return err
}

// ReadWAV reads a 16-bit PCM mono WAV file at 16, 24 or 48 kHz and returns
// its audio at 48 kHz.
func ReadWAV(path string) ([]int16, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseWAV(b)
}

// ParseWAV decodes a 16-bit PCM mono WAV at 16, 24 or 48 kHz to 48 kHz.
func ParseWAV(b []byte) ([]int16, error) {
	if len(b) < 12 || string(b[:4]) != "RIFF" || string(b[8:12]) != "WAVE" {
		return nil, errors.New("not a WAV file")
	}
	var rate int
	var data []byte
	fmtSeen := false
	for p := 12; p+8 <= len(b); {
		id, n := string(b[p:p+4]), int(binary.LittleEndian.Uint32(b[p+4:]))
		p += 8
		if n < 0 || n > len(b)-p {
			n = len(b) - p
		}
		body := b[p : p+n]
		switch id {
		case "fmt ":
			if n < 16 {
				return nil, errors.New("WAV fmt chunk too short")
			}
			if f := binary.LittleEndian.Uint16(body); f != 1 {
				return nil, fmt.Errorf("WAV format %d is not PCM", f)
			}
			if ch := binary.LittleEndian.Uint16(body[2:]); ch != 1 {
				return nil, fmt.Errorf("WAV has %d channels; want mono", ch)
			}
			if bits := binary.LittleEndian.Uint16(body[14:]); bits != 16 {
				return nil, fmt.Errorf("WAV has %d-bit samples; want 16", bits)
			}
			rate = int(binary.LittleEndian.Uint32(body[4:]))
			fmtSeen = true
		case "data":
			data = body
		}
		p += n + n&1
	}
	switch {
	case !fmtSeen:
		return nil, errors.New("WAV has no fmt chunk")
	case data == nil:
		return nil, errors.New("WAV has no data chunk")
	case rate != 16000 && rate != 24000 && rate != audio.OutRate:
		return nil, fmt.Errorf("WAV rate %d Hz is not 16, 24 or 48 kHz", rate)
	}
	pcm := make([]int16, len(data)/2)
	for i := range pcm {
		pcm[i] = int16(binary.LittleEndian.Uint16(data[2*i:]))
	}
	if rate == audio.OutRate {
		return pcm, nil
	}
	return upsample(pcm, rate)
}

// upsample converts pcm to 48 kHz, compensating the resampler's delay.
func upsample(pcm []int16, rate int) ([]int16, error) {
	r, err := dsp.NewResampler(rate, audio.OutRate)
	if err != nil {
		return nil, err
	}
	ratio := audio.OutRate / rate
	delay := int(r.Delay() + 0.5)
	src := append(pcm, make([]int16, delay/ratio+2)...)
	out := make([]int16, r.OutLen(len(src)))
	n := r.Process(out, src)
	out = out[:n]
	want := len(pcm) * ratio
	if delay >= len(out) {
		return nil, errors.New("WAV too short to resample")
	}
	out = out[delay:]
	return out[:min(want, len(out))], nil
}

// padFrames pads pcm with silence to whole 48 kHz frames.
func padFrames(pcm []int16) []int16 {
	if r := len(pcm) % audio.OutFrameSamples; r != 0 {
		pcm = append(pcm[:len(pcm):len(pcm)], make([]int16, audio.OutFrameSamples-r)...)
	}
	return pcm
}

func primary(tag string) string {
	if i := strings.IndexAny(tag, "-_"); i >= 0 {
		tag = tag[:i]
	}
	return strings.ToLower(tag)
}
