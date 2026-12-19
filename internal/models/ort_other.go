//go:build !((darwin || linux) && (amd64 || arm64))

package models

import (
	"fmt"
	"runtime"
)

// CheckORT reports that this platform cannot load ONNX Runtime.
func CheckORT(string, uint32) (string, error) {
	return "", fmt.Errorf("loading ONNX Runtime is not supported on %s/%s", runtime.GOOS, runtime.GOARCH)
}
