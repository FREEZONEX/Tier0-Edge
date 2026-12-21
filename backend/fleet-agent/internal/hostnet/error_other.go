//go:build !windows

package hostnet

import (
	"errors"
	"syscall"
)

func platformNetworkOutcome(err error) string {
	switch {
	case errors.Is(err, syscall.ECONNREFUSED):
		return "refused"
	case errors.Is(err, syscall.ENETUNREACH), errors.Is(err, syscall.EHOSTUNREACH):
		return "unreachable"
	default:
		return "unavailable"
	}
}
