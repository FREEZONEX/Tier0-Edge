//go:build windows

package onboard

import (
	"errors"
	"net"
)

func listen(string) (net.Listener, func(), error) {
	return nil, nil, errors.New("Edge onboarding socket is not supported on this platform")
}
