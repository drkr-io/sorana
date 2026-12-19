//go:build !((darwin || linux) && (amd64 || arm64))

package ort

import (
	"fmt"
	"runtime"
)

// Runtime is a loaded ONNX Runtime library; this platform has none.
type Runtime struct{}

// Session is a model loaded into ONNX Runtime; this platform has none.
type Session struct{}

// Load reports that this platform cannot load ONNX Runtime.
func Load(string, uint32) (*Runtime, error) {
	return nil, fmt.Errorf("ort: loading ONNX Runtime is not supported on %s/%s", runtime.GOOS, runtime.GOARCH)
}

// Version is empty.
func (*Runtime) Version() string { return "" }

// NewSession fails: there is no runtime.
func (*Runtime) NewSession(string, int) (*Session, error) { return nil, errClosed }

// Run fails: there is no runtime.
func (*Session) Run(_, _ []Tensor) error { return errClosed }

// Close does nothing.
func (*Session) Close() {}
