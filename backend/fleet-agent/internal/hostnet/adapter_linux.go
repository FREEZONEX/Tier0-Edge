package hostnet

import (
	"net"
	"os"
	"path/filepath"
	"strings"
)

func physicalAdapter(iface net.Interface) bool {
	return physicalLinuxLink(iface.Name, 0)
}

func physicalLinuxLink(name string, depth int) bool {
	if depth > 4 || filepath.Base(name) != name {
		return false
	}
	root := filepath.Join("/sys/class/net", name)
	// VLAN、bond 只在下层能追溯到真实/直通网卡时允许。
	if _, err := os.Stat(filepath.Join(root, "device")); err == nil {
		return true
	}
	links, err := filepath.Glob(filepath.Join(root, "lower_*"))
	if err != nil || len(links) == 0 {
		return false
	}
	for _, link := range links {
		if !physicalLinuxLink(strings.TrimPrefix(filepath.Base(link), "lower_"), depth+1) {
			return false
		}
	}
	return true
}
