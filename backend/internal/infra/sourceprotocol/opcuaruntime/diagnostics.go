package opcuaruntime

import (
	"errors"
	"net"
	"syscall"
)

// connectionNames are the transport errors node-opcua surfaced from its own
// connection wrappers. Backend and Stream diagnostics already use them.
var connectionNames = map[syscall.Errno]string{
	syscall.ECONNREFUSED: "ECONNREFUSED",
	syscall.ECONNRESET:   "ECONNRESET",
	syscall.ETIMEDOUT:    "ETIMEDOUT",
	syscall.EHOSTUNREACH: "EHOSTUNREACH",
	syscall.ENETUNREACH:  "ENETUNREACH",
}

// connectionCode names a refused, reset or unreachable transport. A DNS
// failure carries no errno, so it is classified by kind; anything else is not
// a connection error and returns "".
func connectionCode(err error) string {
	var lookup *net.DNSError
	if errors.As(err, &lookup) {
		if lookup.IsNotFound {
			return "ENOTFOUND"
		}
		if lookup.IsTemporary {
			return "EAI_AGAIN"
		}
		return ""
	}
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return ""
	}
	return connectionNames[errno]
}
