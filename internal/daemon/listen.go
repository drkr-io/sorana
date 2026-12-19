package daemon

import (
	"fmt"
	"net"

	"drkr.io/sorana/internal/config"
)

// Listen opens the listeners cfg configures for Serve: the agent socket
// and, when cfg.Remote is set, the remote TCP listener. Serve speaks only
// mutual TLS 1.3 on the TCP listener; it is never served in plaintext.
func Listen(cfg *config.Config) ([]net.Listener, error) {
	sock, err := listenSocket(cfg.Socket)
	if err != nil {
		return nil, err
	}
	lis := []net.Listener{sock}
	if cfg.Remote != nil {
		tcp, err := net.Listen("tcp", cfg.Remote.Address)
		if err != nil {
			_ = sock.Close()
			return nil, fmt.Errorf("daemon: remote listener: %w", err)
		}
		lis = append(lis, tcp)
	}
	return lis, nil
}
