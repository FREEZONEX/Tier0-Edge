package runtimeenv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
)

const (
	WindowsNetworkLocal  = "local"
	WindowsNetworkLAN    = "lan"
	WindowsNetworkCustom = "custom"
	WindowsLANIPEnv      = "TIER0_WINDOWS_NATIVE_LAN_IP"
	NativeLANIPEnv       = "TIER0_NATIVE_LAN_IP"
	NativeNetworkAll     = "all"
)

type NativeNetwork struct {
	Mode     string `json:"mode"`
	IP       string `json:"ip,omitempty"`
	Port     int    `json:"port"`
	Firewall bool   `json:"firewall,omitempty"`
}

type WindowsNetwork = NativeNetwork

func (n NativeNetwork) LocalURL() string {
	return "http://" + net.JoinHostPort(NativeWindowsHTTPHost, strconv.Itoa(n.Port))
}

func (n NativeNetwork) URL() string {
	if n.IP == "" {
		return n.LocalURL()
	}
	return "http://" + net.JoinHostPort(n.IP, strconv.Itoa(n.Port))
}

type InterfaceIPv4 struct {
	Name string
	IP   netip.Addr
}

func WindowsInterfaceIPs() ([]InterfaceIPv4, error) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	var result []InterfaceIPv4
	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addresses, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, address := range addresses {
			prefix, err := netip.ParsePrefix(address.String())
			if err == nil && prefix.Addr().Is4() && prefix.Addr().IsGlobalUnicast() {
				result = append(result, InterfaceIPv4{Name: iface.Name, IP: prefix.Addr()})
			}
		}
	}
	return result, nil
}

func (n NativeNetwork) Validate() error {
	if n.Port < 1 || n.Port > 65535 {
		return errors.New("平台端口必须为 1 到 65535 的整数")
	}
	switch n.Mode {
	case WindowsNetworkLocal:
		if n.IP != "" || n.Firewall {
			return errors.New("仅本机模式不需要指定 IP 或放行防火墙")
		}
		return nil
	case WindowsNetworkLAN, WindowsNetworkCustom:
	default:
		return errors.New("无效的访问范围")
	}
	ip, err := netip.ParseAddr(n.IP)
	if err != nil || !ip.Is4() || !ip.IsGlobalUnicast() {
		return errors.New("请输入本机网卡上的有效 IPv4 地址")
	}
	addresses, err := WindowsInterfaceIPs()
	if err != nil {
		return fmt.Errorf("读取本机网卡：%w", err)
	}
	for _, address := range addresses {
		if address.IP == ip {
			return nil
		}
	}
	return fmt.Errorf("IP %s 未配置在已启用的本机网卡上", n.IP)
}

func WindowsNetworkPath(root string) string {
	return filepath.Join(root, "state", "network.json")
}

func ReadNativeNetworkFile(path string) (NativeNetwork, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return NativeNetwork{}, err
	}
	var network NativeNetwork
	if err := json.Unmarshal(raw, &network); err != nil {
		return network, fmt.Errorf("invalid network configuration: %w", err)
	}
	return network, nil
}

// Existing installations keep their actual platform port, including custom ports
// stored by older packages in environment.json.
func ReadWindowsNetwork(root string) (WindowsNetwork, error) {
	path := WindowsNetworkPath(root)
	network, err := ReadNativeNetworkFile(path)
	if !os.IsNotExist(err) {
		return network, err
	}
	port, _ := strconv.Atoi(NativeDefaultHTTPPort)
	raw, err := os.ReadFile(filepath.Join(root, "state", "environment.json"))
	if err == nil {
		var settings map[string]string
		if err = json.Unmarshal(raw, &settings); err != nil {
			return WindowsNetwork{}, err
		}
		if value := settings["NATIVE_HTTP_PORT"]; value != "" {
			port, err = strconv.Atoi(value)
			if err != nil {
				return WindowsNetwork{}, err
			}
		}
	} else if !os.IsNotExist(err) {
		return WindowsNetwork{}, err
	} else if raw, err = os.ReadFile(filepath.Join(root, "state", "ports.json")); err == nil {
		var ports struct{ Offset int }
		if err = json.Unmarshal(raw, &ports); err != nil {
			return WindowsNetwork{}, err
		}
		port += ports.Offset
	} else if !os.IsNotExist(err) {
		return WindowsNetwork{}, err
	}
	return WindowsNetwork{Mode: WindowsNetworkLocal, Port: port}, nil
}

type windowsNetworkTrialKey struct{}

type windowsNetworkTrial struct {
	config WindowsNetwork
	commit func() error
}

func TrialWindowsNetwork(ctx context.Context, config WindowsNetwork, commit func() error) context.Context {
	return context.WithValue(ctx, windowsNetworkTrialKey{}, windowsNetworkTrial{config, commit})
}

func ResolveWindowsNetwork(ctx context.Context, root string) (WindowsNetwork, func() error, error) {
	if trial, ok := ctx.Value(windowsNetworkTrialKey{}).(windowsNetworkTrial); ok {
		return trial.config, trial.commit, nil
	}
	network, err := ReadWindowsNetwork(root)
	return network, nil, err
}
