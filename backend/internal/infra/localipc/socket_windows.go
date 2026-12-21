//go:build windows

package localipc

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

// ValidateSocketDir verifies that dir is a real directory and not a symlink.
func ValidateSocketDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("socket parent directory must be a real directory")
	}
	return nil
}

// StaleSocket permits removal only when a private Unix socket is absent or its
// peer positively refused the connection. Windows reports Winsock error 10061.
func StaleSocket(err error) bool {
	return false
}

// Listen opens the private runtime pipe with a restrictive DACL granting access
// only to the current user SID and LocalSystem.
func Listen(socket string) (net.Listener, error) {
	if !strings.HasPrefix(socket, `\\.\pipe\`) {
		return nil, ErrProbe
	}
	tokenUser, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, err
	}
	sd := fmt.Sprintf("D:P(A;;GA;;;%s)(A;;GA;;;SY)", tokenUser.User.Sid.String())
	return winio.ListenPipe(socket, &winio.PipeConfig{SecurityDescriptor: sd})
}

// Dial connects to the private runtime pipe.
func Dial(ctx context.Context, address string) (net.Conn, error) {
	if strings.HasPrefix(address, `\\.\pipe\`) {
		return winio.DialPipeContext(ctx, address)
	}
	return (&net.Dialer{}).DialContext(ctx, "tcp", address)
}
