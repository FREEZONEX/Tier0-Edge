package hostnet

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"net/url"
	"os"
	"strings"
)

var (
	ErrInvalid     = errors.New("FLEET_HOST_NETWORK_INVALID_REQUEST")
	ErrDenied      = errors.New("FLEET_HOST_NETWORK_TARGET_DENIED")
	ErrUnavailable = errors.New("FLEET_HOST_NETWORK_UNAVAILABLE")
)

// Policy 是一次诊断的接口与代理快照，所有连接都只能使用已经验证的固定 IP。
type Policy struct {
	networks   []netip.Prefix
	own        map[netip.Addr]bool
	proxies    map[netip.Addr]bool
	proxyNames map[string]bool
}

func NewPolicy(ctx context.Context) (*Policy, error) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, ErrUnavailable
	}
	p := &Policy{own: make(map[netip.Addr]bool), proxies: make(map[netip.Addr]bool), proxyNames: make(map[string]bool)}
	for _, iface := range interfaces {
		addresses, err := iface.Addrs()
		if err != nil {
			return nil, ErrUnavailable
		}
		for _, address := range addresses {
			prefix, err := netip.ParsePrefix(address.String())
			if err != nil {
				continue
			}
			p.own[prefix.Addr().Unmap()] = true
			if PhysicalInterface(iface) && prefix.Addr().IsPrivate() {
				p.networks = append(p.networks, prefix)
			}
		}
	}
	// 不使用任何代理；同时拒绝把代理本身当作现场设备探测。
	for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
		value := os.Getenv(key)
		if value == "" {
			continue
		}
		if !strings.Contains(value, "://") {
			value = "http://" + value
		}
		u, err := url.Parse(value)
		if err != nil || u.Hostname() == "" {
			continue
		}
		p.proxyNames[strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")] = true
		if address, err := netip.ParseAddr(u.Hostname()); err == nil {
			p.proxies[address.Unmap()] = true
		}
	}
	if ctx.Err() != nil {
		return nil, ErrUnavailable
	}
	return p, nil
}

// PhysicalInterface 排除回环、隧道、容器网桥和常见 VPN 适配器。
func PhysicalInterface(iface net.Interface) bool {
	if iface.Flags&net.FlagUp == 0 || iface.Flags&(net.FlagLoopback|net.FlagPointToPoint) != 0 || len(iface.HardwareAddr) < 6 || !physicalAdapter(iface) {
		return false
	}
	return true
}

func (p *Policy) AllowsHost(host string) bool {
	return !p.proxyNames[strings.TrimSuffix(strings.ToLower(host), ".")]
}

// Source 返回目标所在物理网段的本机地址，避免由默认出口选择其他网络。
func (p *Policy) Source(address netip.Addr) netip.Addr {
	for _, prefix := range p.networks {
		if prefix.Contains(address) {
			return prefix.Addr()
		}
	}
	return netip.Addr{}
}

func (p *Policy) Allows(address netip.Addr) bool {
	address = address.Unmap()
	if !address.IsValid() || address.Zone() != "" || address == netip.MustParseAddr("fd00:ec2::254") || !address.IsPrivate() || !address.IsGlobalUnicast() || p.own[address] || p.proxies[address] {
		return false
	}
	for _, prefix := range p.networks {
		if !prefix.Contains(address) {
			continue
		}
		if address.Is4() {
			// IPv4 的网段地址和广播地址不属于单个设备。
			base := prefix.Masked().Addr().As4()
			ip := address.As4()
			bits := prefix.Bits()
			if bits < 31 {
				v := uint32(ip[0])<<24 | uint32(ip[1])<<16 | uint32(ip[2])<<8 | uint32(ip[3])
				b := uint32(base[0])<<24 | uint32(base[1])<<16 | uint32(base[2])<<8 | uint32(base[3])
				if v == b || v == b|(^uint32(0)>>bits) {
					continue
				}
			}
		}
		return true
	}
	return false
}

// AllowsDiscoveredLinkLocal 仅供已验证单接口的 DNS-SD 广告使用；不能授权请求传入的 zone 或地址。
func (p *Policy) AllowsDiscoveredLinkLocal(address netip.Addr) bool {
	address = address.WithZone("")
	return address.Is6() && address.IsLinkLocalUnicast() && !p.own[address] && !p.proxies[address]
}

func ValidHost(host string) bool {
	if host == "" || len(host) > 253 || strings.TrimSpace(host) != host || strings.ContainsAny(host, "/\\%@[] \t\r\n") {
		return false
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.Zone() == ""
	}
	if strings.Contains(host, ":") {
		return false
	}
	for _, label := range strings.Split(strings.TrimSuffix(host, "."), ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, char := range label {
			if !(char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' || char >= '0' && char <= '9' || char == '-') {
				return false
			}
		}
	}
	return true
}
