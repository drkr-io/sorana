// Package ort is a minimal binding to the ONNX Runtime C API, loaded at
// run time through purego, so the build needs no cgo. It covers what
// Sorana's local models need: one environment per process, sessions
// created from a model file, and Run on float32 and int64 tensors.
package ort

import (
	"errors"
	"fmt"
)

// Tensor is a named tensor passed to or returned from Session.Run.
//
// An input sets Name, Shape and exactly one of Float32 and Int64, whose
// length is the product of Shape. An output sets Name and Float32, sized
// to the output's element count; Run copies the output into it. Shape is
// ignored on outputs.
type Tensor struct {
	Name    string
	Shape   []int64
	Float32 []float32
	Int64   []int64
}

// elements returns the element count of shape.
func elements(shape []int64) (int64, error) {
	n := int64(1)
	for _, d := range shape {
		if d < 0 {
			return 0, fmt.Errorf("negative dimension in shape %v", shape)
		}
		n *= d
	}
	return n, nil
}

// check validates an input tensor.
func (t *Tensor) check() error {
	n, err := elements(t.Shape)
	if err != nil {
		return fmt.Errorf("ort: input %q: %w", t.Name, err)
	}
	switch {
	case (t.Float32 == nil) == (t.Int64 == nil):
		return fmt.Errorf("ort: input %q: set exactly one of Float32 and Int64", t.Name)
	case t.Float32 != nil && int64(len(t.Float32)) != n,
		t.Int64 != nil && int64(len(t.Int64)) != n:
		return fmt.Errorf("ort: input %q: data length does not match shape %v", t.Name, t.Shape)
	case n == 0:
		return fmt.Errorf("ort: input %q: empty tensor", t.Name)
	}
	return nil
}

var errClosed = errors.New("ort: session closed")
