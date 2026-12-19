// Package dsp holds the engine's audio signal code: Opus encoding and
// decoding, resampling and PCM ring buffers. Frame types and rates are
// those of package audio.
package dsp

import (
	"fmt"

	"github.com/pion/opus"

	"drkr.io/sorana/audio"
)

const (
	// MaxPacketBytes is the largest Opus packet Encoder writes: one frame
	// (RFC 6716 §3.2.1).
	MaxPacketBytes = 1275
	// maxPacketMillis is the longest audio one Opus packet carries (RFC 6716
	// §3.2.5).
	maxPacketMillis = 120
	// DefaultBitrate is the Encoder bitrate for speech, in bits per second.
	DefaultBitrate = 32000
)

// Decoder decodes one inbound Opus stream to mono int16 PCM at a fixed rate,
// downmixing stereo packets. Decode the Participant stream at InRate: the
// Opus decoder resamples internally, so no Resampler is needed. The returned
// PCM aliases the Decoder's buffer and is valid until the next call. A
// Decoder does not allocate per packet and is not safe for concurrent use.
type Decoder struct {
	dec   opus.Decoder
	pcm   []int16 // maxPacketMillis of audio
	frame int     // samples in FrameDuration
}

// NewDecoder returns a Decoder producing rate Hz: 8000, 12000, 16000, 24000
// or 48000.
func NewDecoder(rate int) (*Decoder, error) {
	dec, err := opus.NewDecoderWithOutput(rate, 1)
	if err != nil {
		return nil, fmt.Errorf("audio: opus decoder at %d Hz: %w", rate, err)
	}
	ms := int(audio.FrameDuration.Milliseconds())
	return &Decoder{
		dec:   dec,
		pcm:   make([]int16, rate/1000*maxPacketMillis),
		frame: rate / 1000 * ms,
	}, nil
}

// Decode decodes one packet. A packet carries 2.5 to 120 ms, so the result
// may hold any number of samples up to 120 ms; callers cut it into frames.
func (d *Decoder) Decode(packet []byte) ([]int16, error) {
	n, err := d.dec.DecodeToInt16(packet, d.pcm)
	if err != nil {
		return nil, fmt.Errorf("audio: opus decode: %w", err)
	}
	return d.pcm[:n], nil
}

// Conceal synthesises one frame in place of a lost packet (packet loss
// concealment).
func (d *Decoder) Conceal() (audio.Frame, error) {
	f := d.pcm[:d.frame]
	if err := d.dec.DecodePLC(f); err != nil {
		return nil, fmt.Errorf("audio: opus concealment: %w", err)
	}
	return f, nil
}

// Recover rebuilds one lost frame from the in-band forward error correction
// in next, the packet that followed the loss, concealing it when next
// carries none. Decode next afterwards as usual.
func (d *Decoder) Recover(next []byte) (audio.Frame, error) {
	f := d.pcm[:d.frame]
	if err := d.dec.DecodeFEC(next, f); err != nil {
		return nil, fmt.Errorf("audio: opus forward error correction: %w", err)
	}
	return f, nil
}

// Encoder encodes outbound 48 kHz frames into Opus packets.
//
// pion/opus v0.2.0 encodes 48 kHz, 20 ms CELT-only packets; it has no SILK or
// hybrid mode selection, no DTX and no in-band FEC, and its speech quality
// against libopus VoIP is unmeasured. An Encoder does not allocate per frame
// and is not safe for concurrent use.
type Encoder struct {
	enc *opus.Encoder
	pcm [audio.OutFrameSamples]float32
}

// NewEncoder returns an Encoder at bitrate bits per second (6000 to 510000).
func NewEncoder(bitrate int) (*Encoder, error) {
	enc, err := opus.NewEncoder(
		opus.WithSampleRate(audio.OutRate),
		opus.WithChannels(1),
		opus.WithApplication(opus.ApplicationVoIP),
		opus.WithBitrate(bitrate),
	)
	if err != nil {
		return nil, fmt.Errorf("audio: opus encoder: %w", err)
	}
	return &Encoder{enc: enc}, nil
}

// Encode encodes one OutRate frame into packet, which should hold
// MaxPacketBytes, and returns the packet length.
func (e *Encoder) Encode(f audio.Frame, packet []byte) (int, error) {
	if len(f) != audio.OutFrameSamples {
		return 0, fmt.Errorf("audio: opus encode: frame has %d samples, want %d", len(f), audio.OutFrameSamples)
	}
	for i, v := range f {
		e.pcm[i] = float32(v) / 32768
	}
	n, err := e.enc.EncodeFloat32(e.pcm[:], packet)
	if err != nil {
		return 0, fmt.Errorf("audio: opus encode: %w", err)
	}
	return n, nil
}
