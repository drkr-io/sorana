//go:build unix

package daemon

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"

	"drkr.io/sorana/internal/config"
)

// reloadSignal makes the daemon reload its Principals and certificates.
var reloadSignal os.Signal = syscall.SIGHUP

// listenSocket opens the agent socket in a directory owned by this
// process's user. By default the socket is mode 0600 in a directory of
// mode 0700. With a group, both belong to that group and the modes are
// 0660 and 0750, so the group's members can connect. A stale socket left
// by a crashed daemon is removed; a live one is an error.
func listenSocket(s config.Socket) (net.Listener, error) {
	dirMode, sockMode, gid := fs.FileMode(0o700), fs.FileMode(0o600), -1
	if s.Group != "" {
		var err error
		if gid, err = lookupGroup(s.Group); err != nil {
			return nil, err
		}
		dirMode, sockMode = 0o750, 0o660
	}
	path := s.Path
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return nil, fmt.Errorf("daemon: socket directory: %w", err)
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return nil, fmt.Errorf("daemon: socket directory: %w", err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !fi.IsDir() || !ok || int(st.Uid) != os.Getuid() {
		return nil, fmt.Errorf("daemon: socket directory %s is not a directory owned by UID %d", dir, os.Getuid())
	}
	if gid >= 0 && int(st.Gid) != gid {
		if err := os.Chown(dir, -1, gid); err != nil {
			return nil, fmt.Errorf("daemon: socket directory group: %w", err)
		}
	}
	// MkdirAll applies the umask and keeps an existing directory's mode.
	if fi.Mode().Perm() != dirMode {
		if err := os.Chmod(dir, dirMode); err != nil {
			return nil, fmt.Errorf("daemon: socket directory: %w", err)
		}
	}
	if err := removeStale(path); err != nil {
		return nil, err
	}
	lis, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("daemon: %w", err)
	}
	if gid >= 0 {
		if err := os.Chown(path, -1, gid); err != nil {
			_ = lis.Close()
			return nil, fmt.Errorf("daemon: socket group: %w", err)
		}
	}
	if err := os.Chmod(path, sockMode); err != nil {
		_ = lis.Close()
		return nil, fmt.Errorf("daemon: socket mode: %w", err)
	}
	return lis, nil
}

// lookupGroup resolves a group name or numeric GID.
func lookupGroup(g string) (int, error) {
	if gid, err := strconv.Atoi(g); err == nil && gid >= 0 {
		return gid, nil
	}
	grp, err := user.LookupGroup(g)
	if err != nil {
		return 0, fmt.Errorf("daemon: socket.group: %w", err)
	}
	gid, err := strconv.Atoi(grp.Gid)
	if err != nil {
		return 0, fmt.Errorf("daemon: socket.group %q has GID %q", g, grp.Gid)
	}
	return gid, nil
}

func removeStale(path string) error {
	fi, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("daemon: socket: %w", err)
	}
	if fi.Mode().Type() != fs.ModeSocket {
		return fmt.Errorf("daemon: %s exists and is not a socket", path)
	}
	if c, err := net.Dial("unix", path); err == nil {
		_ = c.Close()
		return fmt.Errorf("daemon: another process is listening on %s", path)
	}
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("daemon: remove stale socket: %w", err)
	}
	return nil
}
