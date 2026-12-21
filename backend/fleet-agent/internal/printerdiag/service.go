// Package printerdiag 仅发现本地链路打印服务并执行只读 IPP 属性查询。
package printerdiag

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"backend/fleet-agent/internal/hostnet"
	"backend/internal/fleetprotocol"
)

const (
	discoveryWindow       = 3 * time.Second
	advertisementLifetime = 2 * time.Minute
	maxPrinters           = 64
)

// Printer 复用管理协议，避免 Agent 与 Backend 各自维护结果形状。
type Printer = fleetprotocol.NetworkPrinter

type DiscoveryResult struct {
	Outcome   string
	CheckedAt int64
	Printers  []Printer
}

type StatusResult struct {
	Outcome   string
	CheckedAt int64
	Printer   *Printer
}

// Service 的发现缓存仅存在于当前 Agent 进程，重启后必须重新发现。
type Service struct {
	mu       sync.Mutex
	printers map[string]advertisement
}

type advertisement struct {
	printer Printer
	ip      net.IP
	localIP net.IP
	iface   net.Interface
	subnet  *net.IPNet
	expires time.Time
}

func NewService() *Service {
	return &Service{printers: make(map[string]advertisement)}
}

// Discover 只查询固定的两个 .local 服务类型，不解析外部 DNS 或扫描地址。
func (s *Service) Discover(ctx context.Context) (DiscoveryResult, error) {
	result := DiscoveryResult{CheckedAt: time.Now().UnixMilli(), Printers: []Printer{}}
	if err := ctx.Err(); err != nil {
		result.Outcome = "timedOut"
		return result, nil
	}
	window, cancel := context.WithTimeout(ctx, discoveryWindow)
	defer cancel()
	ads, partial, available := discover(window)
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if available {
		s.printers = make(map[string]advertisement)
	}
	for id, old := range s.printers {
		if !old.expires.After(now) {
			delete(s.printers, id)
		}
	}
	for _, ad := range ads {
		if len(result.Printers) == maxPrinters {
			partial = true
			break
		}
		s.printers[ad.printer.ID] = ad
		result.Printers = append(result.Printers, ad.printer)
	}
	sort.Slice(result.Printers, func(i, j int) bool { return result.Printers[i].ID < result.Printers[j].ID })
	switch {
	case ctx.Err() != nil:
		result.Outcome = "timedOut"
		if len(result.Printers) > 0 {
			result.Outcome = "partial"
		}
	case !available:
		result.Outcome = "unavailable"
	case partial:
		result.Outcome = "partial"
	case len(result.Printers) == 0:
		result.Outcome = "notFound"
	default:
		result.Outcome = "ok"
	}
	return result, nil
}

// Status 只接受本进程近期发现的服务标识，客户端不能传入地址或 URL。
func (s *Service) Status(ctx context.Context, printerID string) (StatusResult, error) {
	result := StatusResult{CheckedAt: time.Now().UnixMilli()}
	s.mu.Lock()
	ad, ok := s.printers[printerID]
	if ok && !ad.expires.After(time.Now()) {
		delete(s.printers, printerID)
		ok = false
	}
	s.mu.Unlock()
	if !ok {
		result.Outcome = "notFound"
		return result, nil
	}
	policy, err := hostnet.NewPolicy(ctx)
	if err != nil {
		result.Outcome = "unavailable"
		return result, nil
	}
	if !allowedSource(policy, ad.ip) {
		return result, hostnet.ErrDenied
	}
	if !policy.AllowsHost(ad.printer.Host) {
		return result, hostnet.ErrDenied
	}
	if outcome := linkState(ad); outcome != "ok" {
		result.Outcome = outcome
		return result, nil
	}
	printer, outcome := queryIPP(ctx, ad)
	result.Outcome = outcome
	if outcome == "ok" {
		result.Printer = &printer
	}
	return result, nil
}

func linkState(ad advertisement) string {
	iface, err := net.InterfaceByIndex(ad.iface.Index)
	if err != nil {
		return "unavailable"
	}
	if !ad.expires.After(time.Now()) {
		return "notFound"
	}
	if iface.Name != ad.iface.Name || iface.Flags&net.FlagUp == 0 {
		return "unreachable"
	}
	if !physicalLink(*iface) {
		return "unavailable"
	}
	addrs, err := iface.Addrs()
	if err != nil {
		return "unavailable"
	}
	for _, addr := range addrs {
		ip, subnet, err := net.ParseCIDR(addr.String())
		if err == nil && ip.Equal(ad.localIP) && subnet.Contains(ad.ip) && safeUnicast(ad.ip) {
			return "ok"
		}
	}
	return "unreachable"
}

func safeUnicast(ip net.IP) bool {
	if ip == nil || ip.IsLoopback() || ip.IsUnspecified() || ip.IsMulticast() {
		return false
	}
	// IPv4 链路本地与已知 IPv6 元数据地址不作为打印目标；IPv6 链路本地靠接口 zone 绑定。
	return (ip.IsPrivate() || ip.To4() == nil && ip.IsLinkLocalUnicast()) && !ip.Equal(net.ParseIP("fd00:ec2::254"))
}

func safeText(value string, limit int) bool {
	return value != "" && len(value) <= limit && !strings.ContainsFunc(value, unicode.IsControl)
}

func safeHost(host string) bool {
	if !strings.HasSuffix(strings.ToLower(host), ".local.") || len(host) > 253 {
		return false
	}
	for _, label := range strings.Split(strings.TrimSuffix(host, "."), ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

func resourcePath(raw string) (string, bool) {
	if !safeText(raw, 512) || strings.ContainsAny(raw, "%?#\\:@") {
		return "", false
	}
	path := "/" + strings.TrimPrefix(raw, "/")
	if strings.Contains(path, "//") {
		return "", false
	}
	for _, segment := range strings.Split(path, "/") {
		if segment == "." || segment == ".." {
			return "", false
		}
	}
	u, err := url.ParseRequestURI(path)
	return path, err == nil && u.Path == path && u.RawQuery == "" && u.Fragment == ""
}

func makeAdvertisement(instance, service, host string, port uint16, rp string, ip net.IP, link discoveryLink, ttl uint32) (advertisement, bool) {
	if !safeText(instance, 255) || !safeHost(host) || !ip.Equal(link.source) || !safeUnicast(ip) || !link.subnet.Contains(ip) || ip.Equal(link.localIP) {
		return advertisement{}, false
	}
	if link.policy != nil && !link.policy.AllowsHost(strings.TrimSuffix(host, ".")) {
		return advertisement{}, false
	}
	if port == 0 {
		return advertisement{}, false
	}
	path, ok := resourcePath(rp)
	if !ok || ttl == 0 {
		return advertisement{}, false
	}
	scheme := "ipp"
	if service == "_ipps._tcp.local." {
		scheme = "ipps"
	}
	printerURI := (&url.URL{Scheme: scheme, Host: net.JoinHostPort(strings.TrimSuffix(host, "."), strconv.Itoa(int(port))), Path: path}).String()
	identity := fmt.Sprintf("%s|%d|%s|%d|%s", strings.ToLower(instance), link.iface.Index, ip.String(), port, path)
	hash := sha256.Sum256([]byte(identity))
	lifetime := min(time.Duration(ttl)*time.Second, advertisementLifetime)
	printer := Printer{ID: "dns-sd:" + hex.EncodeToString(hash[:]), Name: strings.TrimSuffix(instance, "."+service), Host: strings.TrimSuffix(host, "."), Port: int(port), URI: printerURI}
	return advertisement{printer: printer, ip: append(net.IP(nil), ip...), localIP: append(net.IP(nil), link.localIP...), iface: link.iface, subnet: link.subnet, expires: time.Now().Add(lifetime)}, true
}
