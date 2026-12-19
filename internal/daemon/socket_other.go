//go:build !unix

package daemon

import (
	"fmt"
	"net"
	"os"
	"runtime"

	"drkr.io/sorana/internal/config"
)

// reloadSignal is nil: this platform has no SIGHUP.
var reloadSignal os.Signal

// listenSocket is not supported on this platform.
func listenSocket(config.Socket) (net.Listener, error) {
	return nil, fmt.Errorf("daemon: the agent socket is not supported on %s", runtime.GOOS)
}
