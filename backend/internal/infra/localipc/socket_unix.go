//go:build !windows

package localipc

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"time"
)

// StaleSocket permits removal only when a private Unix socket is absent or its
// peer positively refused the connection. Windows reports Winsock error 10061.
func StaleSocket(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) ||
		(runtime.GOOS == "windows" && errors.Is(err, syscall.Errno(10061)))
}

// ValidateSocketDir ensures the parent directory of a private Unix socket is a
// real directory (not a symlink), owned by the current effective user, and not
// group- or world-writable.
func ValidateSocketDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("socket parent directory must be a real directory")
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return errors.New("unable to verify socket parent directory ownership")
	}
	if stat.Uid != uint32(os.Geteuid()) {
		return errors.New("socket parent directory owner mismatch")
	}
	if info.Mode().Perm()&0o022 != 0 {
		return errors.New("socket parent directory must not be group or world writable")
	}
	return nil
}

// Listen opens a private Unix socket for a local runtime. A socket left by a
// crashed process is reclaimed only when its peer positively refused the
// connection; a live instance, a regular file or a symbolic link is never
// replaced.
func Listen(socket string) (net.Listener, error) {
	if !filepath.IsAbs(socket) {
		return nil, errors.New("absolute socket path required")
	}
	dir := filepath.Dir(socket)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	if err := ValidateSocketDir(dir); err != nil {
		return nil, err
	}
	if info, err := os.Lstat(socket); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, ErrOccupied
		}
		if connection, err := net.DialTimeout("unix", socket, 100*time.Millisecond); err == nil {
			_ = connection.Close()
			return nil, ErrRunning
		} else if !StaleSocket(err) {
			return nil, ErrProbe
		}
		if err := os.Remove(socket); err != nil {
			return nil, err
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	listener, err := net.Listen("unix", socket)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(socket, 0600); err != nil {
		_ = listener.Close()
		return nil, err
	}
	return listener, nil
}

// Dial connects to the private runtime address.
func Dial(ctx context.Context, address string) (net.Conn, error) {
	return (&net.Dialer{}).DialContext(ctx, "unix", address)
}
