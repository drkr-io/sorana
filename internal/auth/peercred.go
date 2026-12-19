package auth

import (
	"fmt"
	"net"

	"google.golang.org/grpc/credentials"
)

// PeerInfo is the AuthInfo of a Unix-socket connection: the peer's UID as
// the kernel reports it.
type PeerInfo struct {
	credentials.CommonAuthInfo
	UID uint32
}

// AuthType implements credentials.AuthInfo.
func (PeerInfo) AuthType() string { return "unix-peercred" }

// peerHandshake reads the peer UID of a Unix-socket connection
// (SO_PEERCRED on Linux, LOCAL_PEERCRED on macOS) into a PeerInfo. The
// socket's file permissions keep the channel private, so it is reported as
// PrivacyAndIntegrity.
func peerHandshake(uc *net.UnixConn) (net.Conn, credentials.AuthInfo, error) {
	raw, err := uc.SyscallConn()
	if err != nil {
		return nil, nil, fmt.Errorf("auth: peer credentials: %w", err)
	}
	var uid uint32
	var credErr error
	if err := raw.Control(func(fd uintptr) { uid, credErr = peerUID(fd) }); err != nil {
		return nil, nil, fmt.Errorf("auth: peer credentials: %w", err)
	}
	if credErr != nil {
		return nil, nil, fmt.Errorf("auth: peer credentials: %w", credErr)
	}
	return uc, PeerInfo{
		CommonAuthInfo: credentials.CommonAuthInfo{SecurityLevel: credentials.PrivacyAndIntegrity},
		UID:            uid,
	}, nil
}
