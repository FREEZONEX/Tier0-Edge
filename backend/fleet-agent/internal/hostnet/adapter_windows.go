package hostnet

import (
	"net"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.zx2c4.com/wireguard/windows/tunnel/winipcfg"
)

func physicalAdapter(iface net.Interface) bool {
	var size uint32 = 15000
	for attempts := 0; attempts < 3; attempts++ {
		if size > 1<<20 {
			return false
		}
		buffer := make([]byte, size)
		first := (*windows.IpAdapterAddresses)(unsafe.Pointer(&buffer[0]))
		err := windows.GetAdaptersAddresses(windows.AF_UNSPEC, 0, 0, first, &size)
		if err == windows.ERROR_BUFFER_OVERFLOW {
			continue
		}
		if err != nil {
			return false
		}
		for adapter := first; adapter != nil; adapter = adapter.Next {
			if int(adapter.IfIndex) == iface.Index || int(adapter.Ipv6IfIndex) == iface.Index {
				if adapter.OperStatus != 1 || adapter.TunnelType != 0 || (adapter.IfType != 6 && adapter.IfType != 71) {
					return false
				}
				link, err := winipcfg.LUID(adapter.Luid).Interface()
				return err == nil && link.InterfaceAndOperStatusFlags&winipcfg.IAOSFHardwareInterface != 0
			}
		}
		return false
	}
	return false
}
