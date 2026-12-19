//go:build unix

package config

import "syscall"

// MaxSocketPath is the longest Unix socket path the platform accepts, in
// bytes: sun_path minus its terminating NUL.
const MaxSocketPath = len(syscall.RawSockaddrUnix{}.Path) - 1
