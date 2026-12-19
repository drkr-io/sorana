//go:build !linux && !darwin

package auth

import (
	"fmt"
	"runtime"
)

func peerUID(uintptr) (uint32, error) {
	return 0, fmt.Errorf("peer UID lookup is not supported on %s", runtime.GOOS)
}
