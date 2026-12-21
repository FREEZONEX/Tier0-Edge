package runtimeenv

import (
	"fmt"
	"net"
	"net/netip"
	"runtime"
	"strconv"
	"strings"
)

const (
	NativeDefaultHTTPPort = "18080"
	NativeWindowsHTTPHost = "127.0.0.1"
	MaxNativePortOffset   = 40000
)

func NativeServicePorts() [8]string {
	return [8]string{NativeDefaultHTTPPort, "15432", "14222", "11883", "18083", "19732", "19443", "19733"}
}

func CheckNativeServicePorts(httpHost, httpPort string, offset int) error {
	for _, port := range NativeServicePorts() {
		host := "127.0.0.1"
		if port == NativeDefaultHTTPPort {
			host, port = httpHost, httpPort
		} else {
			number, _ := strconv.Atoi(port)
			port = strconv.Itoa(number + offset)
		}
		listener, err := net.Listen("tcp", net.JoinHostPort(host, port))
		if err != nil {
			return fmt.Errorf("port %s is occupied; no existing service was stopped", port)
		}
		listener.Close()
	}
	return nil
}

// SelectNativeLANAddress prefers the local address used by the default route.
// An invalid address means no eligible LAN interface is available.
func SelectNativeLANAddress() (netip.Addr, error) {
	addresses, err := WindowsInterfaceIPs()
	if err != nil {
		return netip.Addr{}, err
	}
	var primary netip.Addr
	// Connecting a UDP socket selects the default route without sending a packet.
	if route, err := net.DialUDP("udp4", nil, net.UDPAddrFromAddrPort(netip.MustParseAddrPort("192.0.2.1:9"))); err == nil {
		primary = route.LocalAddr().(*net.UDPAddr).AddrPort().Addr().Unmap()
		route.Close()
	}
	var candidate netip.Addr
	for _, address := range addresses {
		if !address.IP.IsPrivate() {
			continue
		}
		if runtime.GOOS == "linux" {
			iface, err := net.InterfaceByName(address.Name)
			if err != nil || iface.Flags&net.FlagBroadcast == 0 || iface.Flags&net.FlagPointToPoint != 0 ||
				strings.HasPrefix(iface.Name, "docker") || strings.HasPrefix(iface.Name, "br-") {
				continue
			}
		}
		if address.IP == primary {
			return address.IP, nil
		}
		if !candidate.IsValid() {
			candidate = address.IP
		}
	}
	return candidate, nil
}

// SelectNativeInstallNetwork only probes sockets. The supervisor persists the
// selected configuration under the installation lock before starting services.
func SelectNativeInstallNetwork() (NativeNetwork, int, error) {
	address, err := SelectNativeLANAddress()
	if err != nil {
		return NativeNetwork{}, 0, err
	}
	network := NativeNetwork{Mode: WindowsNetworkLocal}
	if address.IsValid() {
		network.Mode, network.IP = WindowsNetworkLAN, address.String()
	}
	defaultPort, _ := strconv.Atoi(NativeDefaultHTTPPort)
	for offset := 0; offset <= MaxNativePortOffset; offset++ {
		network.Port = defaultPort + offset
		port := strconv.Itoa(network.Port)
		if err := CheckNativeServicePorts(NativeWindowsHTTPHost, port, offset); err != nil {
			continue
		}
		if network.IP != "" {
			listener, err := net.Listen("tcp4", net.JoinHostPort(network.IP, port))
			if err != nil {
				continue
			}
			listener.Close()
		}
		return network, offset, nil
	}
	return NativeNetwork{}, 0, fmt.Errorf("no available set of Tier0 service ports")
}
