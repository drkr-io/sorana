//go:build !unix

package config

// MaxSocketPath is the longest Unix socket path accepted, in bytes.
const MaxSocketPath = 107
