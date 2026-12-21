//go:build !windows

package onboard

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"backend/internal/infra/localipc"
)

// The installer owns directory setup. Never chmod/chown a parent here: its
// traversal permission is the local capability boundary for the companion.
func listen(path string) (net.Listener, func(), error) {
	invalid := errors.New("unsafe Edge onboarding socket directory or existing socket")
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, nil, invalid
	}
	parent := filepath.Dir(path)
	info, err := os.Lstat(parent)
	if err != nil {
		return nil, nil, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || stat.Uid != uint32(os.Geteuid()) || info.Mode().Perm() != 0710 {
		return nil, nil, invalid
	}
	if previous, e := os.Lstat(path); e == nil {
		owner, ok := previous.Sys().(*syscall.Stat_t)
		if !ok || previous.Mode()&os.ModeSocket == 0 || owner.Uid != uint32(os.Geteuid()) {
			return nil, nil, invalid
		}
		connection, dialErr := net.DialTimeout("unix", path, 200*time.Millisecond)
		if dialErr == nil {
			connection.Close()
			return nil, nil, errors.New("Edge onboarding socket already active")
		}
		if !localipc.StaleSocket(dialErr) {
			return nil, nil, invalid
		}
		if err := os.Remove(path); err != nil {
			return nil, nil, err
		}
	} else if !os.IsNotExist(e) {
		return nil, nil, e
	}
	// Bind while inaccessible, then publish the fully permissioned socket. This
	// avoids changing the process-wide umask or briefly exposing a 0777 socket.
	temporary, err := os.MkdirTemp(parent, ".onboard-")
	if err != nil {
		return nil, nil, err
	}
	defer os.RemoveAll(temporary)
	staged := filepath.Join(temporary, "socket")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: staged, Net: "unix"})
	if err != nil {
		return nil, nil, err
	}
	listener.SetUnlinkOnClose(false)
	failed := func(err error) (net.Listener, func(), error) { listener.Close(); return nil, nil, err }
	stagedInfo, err := os.Lstat(staged)
	if err != nil {
		return failed(err)
	}
	stagedOwner, ok := stagedInfo.Sys().(*syscall.Stat_t)
	if !ok {
		return failed(invalid)
	}
	// A setgid parent already gives the socket the companion group. Preserve
	// that inheritance without requiring Backend to join an extra group.
	if stagedOwner.Gid != stat.Gid {
		if err := os.Chown(staged, -1, int(stat.Gid)); err != nil {
			return failed(err)
		}
	}
	if err := os.Chmod(staged, 0660); err != nil {
		return failed(err)
	}
	// Link publishes without replacing an entry created by a concurrent start.
	// The private staging name is removed below; the listening inode stays live.
	if err := os.Link(staged, path); err != nil {
		return failed(err)
	}
	published, err := os.Lstat(path)
	if err != nil {
		return failed(err)
	}
	cleanup := func() {
		current, err := os.Lstat(path)
		if err == nil && os.SameFile(published, current) {
			_ = os.Remove(path)
		}
	}
	return listener, cleanup, nil
}
