//go:build !windows

package printerdiag

import (
	"net"

	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
)

func nativeRefused(error) bool     { return false }
func nativeUnreachable(error) bool { return false }

func multicastReader(conn *net.UDPConn, iface net.Interface, network string) (packetReader, error) {
	if network == "udp4" {
		packet := ipv4.NewPacketConn(conn)
		if err := packet.SetControlMessage(ipv4.FlagTTL|ipv4.FlagInterface, true); err != nil {
			return nil, err
		}
		if err := packet.SetMulticastInterface(&iface); err != nil {
			return nil, err
		}
		if err := packet.SetMulticastTTL(255); err != nil {
			return nil, err
		}
		return func(buf []byte) (int, net.Addr, int, int, error) {
			n, control, source, err := packet.ReadFrom(buf)
			if control == nil {
				return n, source, 0, 0, err
			}
			return n, source, control.TTL, control.IfIndex, err
		}, nil
	}
	packet := ipv6.NewPacketConn(conn)
	if err := packet.SetControlMessage(ipv6.FlagHopLimit|ipv6.FlagInterface, true); err != nil {
		return nil, err
	}
	if err := packet.SetMulticastInterface(&iface); err != nil {
		return nil, err
	}
	if err := packet.SetMulticastHopLimit(255); err != nil {
		return nil, err
	}
	return func(buf []byte) (int, net.Addr, int, int, error) {
		n, control, source, err := packet.ReadFrom(buf)
		if control == nil {
			return n, source, 0, 0, err
		}
		return n, source, control.HopLimit, control.IfIndex, err
	}, nil
}
