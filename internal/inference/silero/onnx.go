package silero

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"

	"google.golang.org/protobuf/encoding/protowire"
)

// ONNX protobuf field numbers (onnx.proto3) the reader needs.
const (
	modelGraph      = 7
	graphNode       = 1
	graphInit       = 5
	nodeAttribute   = 5
	attributeGraph  = 6
	attributeGraphs = 11
	tensorDims      = 1
	tensorDataType  = 2
	tensorFloatData = 4
	tensorName      = 8
	tensorRawData   = 9
	tensorLocation  = 14
	onnxFloat       = 1
)

// tensor is a float32 initializer read from an ONNX model.
type tensor struct {
	dims []int64
	data []float32
}

// readInitializers returns every float32 initializer of the ONNX model in
// b, including those of subgraphs, by name.
func readInitializers(b []byte) (map[string]tensor, error) {
	out := map[string]tensor{}
	found := false
	err := fields(b, func(num protowire.Number, v []byte) error {
		if num != modelGraph {
			return nil
		}
		found = true
		return readGraph(v, out)
	})
	if err != nil {
		return nil, fmt.Errorf("silero: reading ONNX model: %w", err)
	}
	if !found {
		return nil, errors.New("silero: ONNX model has no graph")
	}
	return out, nil
}

func readGraph(b []byte, out map[string]tensor) error {
	return fields(b, func(num protowire.Number, v []byte) error {
		switch num {
		case graphInit:
			return readTensor(v, out)
		case graphNode:
			return fields(v, func(num protowire.Number, v []byte) error {
				if num != nodeAttribute {
					return nil
				}
				return fields(v, func(num protowire.Number, v []byte) error {
					if num == attributeGraph || num == attributeGraphs {
						return readGraph(v, out)
					}
					return nil
				})
			})
		}
		return nil
	})
}

func readTensor(b []byte, out map[string]tensor) error {
	var (
		name     string
		t        tensor
		dtype    uint64
		raw      []byte
		floats   []float32
		external bool
	)
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return protowire.ParseError(n)
		}
		b = b[n:]
		switch {
		case num == tensorDims && typ == protowire.VarintType:
			v, n := protowire.ConsumeVarint(b)
			if n < 0 {
				return protowire.ParseError(n)
			}
			t.dims = append(t.dims, int64(v))
			b = b[n:]
			continue
		case num == tensorDims && typ == protowire.BytesType:
			v, n := protowire.ConsumeBytes(b)
			if n < 0 {
				return protowire.ParseError(n)
			}
			for len(v) > 0 {
				d, m := protowire.ConsumeVarint(v)
				if m < 0 {
					return protowire.ParseError(m)
				}
				t.dims = append(t.dims, int64(d))
				v = v[m:]
			}
			b = b[n:]
			continue
		case num == tensorDataType && typ == protowire.VarintType:
			v, n := protowire.ConsumeVarint(b)
			if n < 0 {
				return protowire.ParseError(n)
			}
			dtype = v
			b = b[n:]
			continue
		case num == tensorLocation && typ == protowire.VarintType:
			v, n := protowire.ConsumeVarint(b)
			if n < 0 {
				return protowire.ParseError(n)
			}
			external = v != 0
			b = b[n:]
			continue
		case num == tensorFloatData && typ == protowire.BytesType:
			v, n := protowire.ConsumeBytes(b)
			if n < 0 {
				return protowire.ParseError(n)
			}
			floats = append(floats, decodeFloats(v)...)
			b = b[n:]
			continue
		case num == tensorFloatData && typ == protowire.Fixed32Type:
			v, n := protowire.ConsumeFixed32(b)
			if n < 0 {
				return protowire.ParseError(n)
			}
			floats = append(floats, math.Float32frombits(v))
			b = b[n:]
			continue
		case num == tensorName && typ == protowire.BytesType:
			v, n := protowire.ConsumeBytes(b)
			if n < 0 {
				return protowire.ParseError(n)
			}
			name = string(v)
			b = b[n:]
			continue
		case num == tensorRawData && typ == protowire.BytesType:
			v, n := protowire.ConsumeBytes(b)
			if n < 0 {
				return protowire.ParseError(n)
			}
			raw = v
			b = b[n:]
			continue
		}
		n = protowire.ConsumeFieldValue(num, typ, b)
		if n < 0 {
			return protowire.ParseError(n)
		}
		b = b[n:]
	}
	if dtype != onnxFloat || external {
		return nil
	}
	t.data = floats
	if raw != nil {
		if len(raw)%4 != 0 {
			return fmt.Errorf("initializer %q: raw data is not float32", name)
		}
		t.data = decodeFloats(raw)
	}
	out[name] = t
	return nil
}

func decodeFloats(b []byte) []float32 {
	f := make([]float32, len(b)/4)
	for i := range f {
		f[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[4*i:]))
	}
	return f
}

// fields calls f with each length-delimited field of the message b,
// skipping the others.
func fields(b []byte, f func(protowire.Number, []byte) error) error {
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return protowire.ParseError(n)
		}
		b = b[n:]
		if typ != protowire.BytesType {
			n = protowire.ConsumeFieldValue(num, typ, b)
			if n < 0 {
				return protowire.ParseError(n)
			}
			b = b[n:]
			continue
		}
		v, n := protowire.ConsumeBytes(b)
		if n < 0 {
			return protowire.ParseError(n)
		}
		b = b[n:]
		if err := f(num, v); err != nil {
			return err
		}
	}
	return nil
}
