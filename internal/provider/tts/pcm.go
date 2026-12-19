package tts

import (
	"encoding/binary"
	"math"

	"drkr.io/sorana/audio"
	"drkr.io/sorana/internal/dsp"
)

// pcmDecoder turns a provider's little-endian int16 byte stream at its
// declared rate into audio.OutRate samples. Chunks may split a sample.
// It is not safe for concurrent use.
type pcmDecoder struct {
	rate int
	rs   *dsp.Resampler // nil at audio.OutRate
	in   []int16
	odd  byte
	half bool // odd holds the low byte of a split sample
}

func newPCMDecoder(rate int) (*pcmDecoder, error) {
	d := &pcmDecoder{rate: rate}
	if rate != audio.OutRate {
		rs, err := dsp.NewResampler(rate, audio.OutRate)
		if err != nil {
			return nil, err
		}
		d.rs = rs
	}
	return d, nil
}

// decode returns b's samples at audio.OutRate in a new slice the caller
// owns, or nil when b completes no sample.
func (d *pcmDecoder) decode(b []byte) []int16 {
	d.in = d.in[:0]
	if d.half && len(b) > 0 {
		d.in = append(d.in, int16(binary.LittleEndian.Uint16([]byte{d.odd, b[0]})))
		b = b[1:]
		d.half = false
	}
	for ; len(b) >= 2; b = b[2:] {
		d.in = append(d.in, int16(binary.LittleEndian.Uint16(b)))
	}
	if len(b) == 1 {
		d.odd, d.half = b[0], true
	}
	return d.resample(d.in)
}

// flush returns the samples still in the resampler's filter, padded with
// silence; nil at audio.OutRate. A split sample left over is dropped.
func (d *pcmDecoder) flush() []int16 {
	if d.rs == nil {
		return nil
	}
	n := int(math.Ceil(d.rs.Delay()*float64(d.rate)/audio.OutRate)) + 1
	d.in = append(d.in[:0], make([]int16, n)...)
	return d.resample(d.in)
}

func (d *pcmDecoder) resample(in []int16) []int16 {
	if len(in) == 0 {
		return nil
	}
	if d.rs == nil {
		return append([]int16(nil), in...)
	}
	out := make([]int16, d.rs.OutLen(len(in)))
	return out[:d.rs.Process(out, in)]
}
