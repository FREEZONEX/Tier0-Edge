package printerdiag

import (
	"encoding/binary"
	"errors"
	"net"
	"strconv"

	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
	"golang.org/x/sys/windows"
)

// Windows 的 x/net 尚未实现控制消息开关；选项值来自 Microsoft ws2ipdef.h。
const windowsReceiveHopLimit = 21

func nativeRefused(err error) bool { return errors.Is(err, windows.WSAECONNREFUSED) }
func nativeUnreachable(err error) bool {
	return errors.Is(err, windows.WSAENETUNREACH) || errors.Is(err, windows.WSAEHOSTUNREACH)
}

func multicastReader(conn *net.UDPConn, iface net.Interface, network string) (packetReader, error) {
	level := windows.IPPROTO_IP
	if network == "udp4" {
		packet := ipv4.NewPacketConn(conn)
		if err := packet.SetMulticastInterface(&iface); err != nil {
			return nil, err
		}
		if err := packet.SetMulticastTTL(255); err != nil {
			return nil, err
		}
	} else {
		level = windows.IPPROTO_IPV6
		packet := ipv6.NewPacketConn(conn)
		if err := packet.SetMulticastInterface(&iface); err != nil {
			return nil, err
		}
		if err := packet.SetMulticastHopLimit(255); err != nil {
			return nil, err
		}
	}
	raw, err := conn.SyscallConn()
	if err != nil {
		return nil, err
	}
	var socketErr error
	if err = raw.Control(func(fd uintptr) {
		socketErr = windows.SetsockoptInt(windows.Handle(fd), level, windows.IP_PKTINFO, 1)
		if socketErr == nil {
			socketErr = windows.SetsockoptInt(windows.Handle(fd), level, windowsReceiveHopLimit, 1)
		}
	}); err != nil {
		return nil, err
	}
	if socketErr != nil {
		return nil, socketErr
	}
	oob := make([]byte, 256)
	return func(buf []byte) (int, net.Addr, int, int, error) {
		n, controlLen, flags, source, err := conn.ReadMsgUDP(buf, oob)
		if err != nil {
			return n, source, 0, 0, err
		}
		if flags&(windows.MSG_TRUNC|windows.MSG_CTRUNC) != 0 {
			return n, source, 0, 0, nil
		}
		hops, index := windowsControl(oob[:controlLen], level)
		return n, source, hops, index, nil
	}, nil
}

// 控制消息按指针尺寸对齐；逐段核实长度，不通过 unsafe 解引用网络输入。
func windowsControl(control []byte, level int) (hops, index int) {
	pointerSize := strconv.IntSize / 8
	headerSize := pointerSize + 8
	for len(control) >= headerSize {
		length := uint64(binary.LittleEndian.Uint32(control[:4]))
		if pointerSize == 8 {
			length = binary.LittleEndian.Uint64(control[:8])
		}
		if length < uint64(headerSize) || length > uint64(len(control)) {
			return 0, 0
		}
		messageLevel := int(binary.LittleEndian.Uint32(control[pointerSize : pointerSize+4]))
		kind := int(binary.LittleEndian.Uint32(control[pointerSize+4 : headerSize]))
		data := control[headerSize:int(length)]
		if messageLevel == level {
			if (kind == windowsReceiveHopLimit || level == windows.IPPROTO_IP && kind == windows.IP_TTL) && len(data) >= 4 {
				hops = int(binary.LittleEndian.Uint32(data[:4]))
			}
			if kind == windows.IP_PKTINFO {
				offset := 4
				if level == windows.IPPROTO_IPV6 {
					offset = 16
				}
				if len(data) >= offset+4 {
					index = int(binary.LittleEndian.Uint32(data[offset : offset+4]))
				}
			}
		}
		next := (int(length) + pointerSize - 1) &^ (pointerSize - 1)
		if next > len(control) {
			break
		}
		control = control[next:]
	}
	return hops, index
}
