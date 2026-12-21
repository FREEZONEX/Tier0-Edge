package hostnet

import (
	"errors"

	"golang.org/x/sys/windows"
)

func platformNetworkOutcome(err error) string {
	switch {
	case errors.Is(err, windows.WSAECONNREFUSED):
		return "refused"
	case errors.Is(err, windows.WSAENETUNREACH), errors.Is(err, windows.WSAEHOSTUNREACH):
		return "unreachable"
	default:
		return "unavailable"
	}
}
