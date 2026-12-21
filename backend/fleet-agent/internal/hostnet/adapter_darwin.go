package hostnet

import (
	"net"
	"syscall"

	"golang.org/x/net/route"
)

func physicalAdapter(iface net.Interface) bool {
	raw, err := route.FetchRIB(syscall.AF_UNSPEC, route.RIBTypeInterface, iface.Index)
	if err != nil {
		return false
	}
	messages, err := route.ParseRIB(route.RIBTypeInterface, raw)
	if err != nil {
		return false
	}
	for _, message := range messages {
		link, ok := message.(*route.InterfaceMessage)
		if !ok || link.Index != iface.Index {
			continue
		}
		for _, value := range link.Sys() {
			metrics, ok := value.(*route.InterfaceMetrics)
			if ok {
				return metrics.Type == 6 || metrics.Type == 71
			}
		}
	}
	return false
}
