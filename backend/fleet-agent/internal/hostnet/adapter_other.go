//go:build !linux && !windows && !darwin

package hostnet

import "net"

func physicalAdapter(iface net.Interface) bool {
	return false
}
