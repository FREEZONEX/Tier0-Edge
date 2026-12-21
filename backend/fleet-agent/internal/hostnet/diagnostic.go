package hostnet

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"net"
	"net/netip"
	"sort"
	"strconv"
	"time"

	"backend/internal/fleetprotocol"

	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
)

const DiagnosticTimeout = 5 * time.Second

// ValidateRequest 逐项拒绝无关参数，防止接口演变成扫描器或通用网络代理。
func ValidateRequest(req fleetprotocol.HostNetworkRequest) error {
	switch req.Operation {
	case "resolveHost", "ping", "tcpConnect":
		if !ValidHost(req.Host) || req.PrinterID != "" {
			return ErrInvalid
		}
		if req.Operation == "tcpConnect" {
			if req.Port < 1 || req.Port > 65535 {
				return ErrInvalid
			}
		} else if req.Port != 0 {
			return ErrInvalid
		}
	case "discoverPrinters":
		if req.Host != "" || req.Port != 0 || req.PrinterID != "" {
			return ErrInvalid
		}
	case "printerStatus":
		if req.Host != "" || req.Port != 0 || len(req.PrinterID) != 71 || req.PrinterID[:7] != "dns-sd:" {
			return ErrInvalid
		}
		for _, c := range req.PrinterID[7:] {
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
				return ErrInvalid
			}
		}
	default:
		return ErrInvalid
	}
	return nil
}

func Diagnose(ctx context.Context, req fleetprotocol.HostNetworkRequest) (fleetprotocol.NetworkDiagnostic, error) {
	result := fleetprotocol.NetworkDiagnostic{Outcome: "unavailable", CheckedAt: time.Now().UnixMilli()}
	if ValidateRequest(req) != nil {
		return result, ErrInvalid
	}
	if req.Operation != "resolveHost" && req.Operation != "ping" && req.Operation != "tcpConnect" {
		return result, ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, DiagnosticTimeout)
	defer cancel()
	policy, err := NewPolicy(ctx)
	if err != nil {
		return result, nil
	}
	if !policy.AllowsHost(req.Host) {
		return result, ErrDenied
	}
	addresses, err := net.DefaultResolver.LookupNetIP(ctx, "ip", req.Host)
	if err != nil {
		var dns *net.DNSError
		if errors.As(err, &dns) && dns.IsNotFound {
			result.Outcome = "notFound"
		} else if ctx.Err() != nil || errors.As(err, &dns) && dns.IsTimeout {
			result.Outcome = "timedOut"
		}
		return result, nil
	}
	if len(addresses) == 0 {
		result.Outcome = "notFound"
		return result, nil
	}
	if len(addresses) > 16 {
		return result, ErrDenied
	}
	unique := make(map[netip.Addr]bool)
	for _, address := range addresses {
		address = address.Unmap()
		if !policy.Allows(address) {
			return result, ErrDenied
		}
		unique[address] = true
	}
	addresses = addresses[:0]
	for address := range unique {
		addresses = append(addresses, address)
	}
	sort.Slice(addresses, func(i, j int) bool { return addresses[i].Compare(addresses[j]) < 0 })
	if req.Operation == "resolveHost" {
		result.Outcome = "ok"
		for _, address := range addresses {
			result.Addresses = append(result.Addresses, address.String())
		}
		return result, nil
	}
	// DNS 只解析一次。仅选择一个地址，不轮询多个地址或端口。
	target := addresses[0]
	if req.Operation == "ping" {
		return ping(ctx, target, policy.Source(target)), nil
	}
	return tcpConnect(ctx, target, policy.Source(target), req.Port), nil
}

func tcpConnect(ctx context.Context, target, source netip.Addr, port int) fleetprotocol.NetworkDiagnostic {
	result := fleetprotocol.NetworkDiagnostic{Outcome: "unavailable", CheckedAt: time.Now().UnixMilli()}
	started := time.Now()
	dialer := net.Dialer{Timeout: 3 * time.Second, LocalAddr: &net.TCPAddr{IP: net.IP(source.AsSlice())}}
	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(target.String(), strconv.Itoa(port)))
	result.CheckedAt = time.Now().UnixMilli()
	if err != nil {
		result.Outcome = networkOutcome(err)
		return result
	}
	_ = conn.Close()
	latency := time.Since(started).Milliseconds()
	result.Outcome, result.LatencyMs = "ok", &latency
	return result
}

func networkOutcome(err error) string {
	var netErr net.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return "timedOut"
	default:
		return platformNetworkOutcome(err)
	}
}

func ping(ctx context.Context, target, source netip.Addr) fleetprotocol.NetworkDiagnostic {
	result := fleetprotocol.NetworkDiagnostic{Outcome: "unavailable", CheckedAt: time.Now().UnixMilli()}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	network, protocol := "udp4", 1
	var requestType, replyType icmp.Type = ipv4.ICMPTypeEcho, ipv4.ICMPTypeEchoReply
	if target.Is6() {
		network, protocol, requestType, replyType = "udp6", 58, ipv6.ICMPTypeEchoRequest, ipv6.ICMPTypeEchoReply
	}
	conn, err := icmp.ListenPacket(network, source.String())
	raw := false
	if err != nil {
		network = "ip4:icmp"
		if target.Is6() {
			network = "ip6:ipv6-icmp"
		}
		conn, err = icmp.ListenPacket(network, source.String())
		raw = true
	}
	// 缺少系统 ICMP 权限是 unavailable，不能据此认定设备不可达。
	if err != nil {
		return result
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	if conn.SetDeadline(deadline) != nil {
		return result
	}
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-done:
		}
	}()
	data := make([]byte, 16)
	if _, err = rand.Read(data); err != nil {
		return result
	}
	message := icmp.Message{Type: requestType, Body: &icmp.Echo{ID: 1, Seq: 1, Data: data}}
	packet, err := message.Marshal(nil)
	if err != nil {
		return result
	}
	var destination net.Addr = &net.UDPAddr{IP: net.IP(target.AsSlice())}
	if raw {
		destination = &net.IPAddr{IP: net.IP(target.AsSlice())}
	}
	started := time.Now()
	if _, err = conn.WriteTo(packet, destination); err != nil {
		result.Outcome = networkOutcome(err)
		return result
	}
	buffer := make([]byte, 1500)
	// 单次 Echo；严格限定读取次数，忽略其他进程的 ICMP 消息。
	for i := 0; i < 32; i++ {
		n, peer, err := conn.ReadFrom(buffer)
		if err != nil {
			result.Outcome = networkOutcome(err)
			if result.Outcome == "timedOut" || ctx.Err() != nil {
				result.Outcome = "noReply"
			}
			return result
		}
		peerIP := peer.String()
		if host, _, e := net.SplitHostPort(peerIP); e == nil {
			peerIP = host
		}
		if peerIP != target.String() {
			continue
		}
		reply, err := icmp.ParseMessage(protocol, buffer[:n])
		if err != nil || reply.Type != replyType {
			continue
		}
		echo, ok := reply.Body.(*icmp.Echo)
		if !ok || echo.Seq != 1 || !bytes.Equal(echo.Data, data) {
			continue
		}
		latency := time.Since(started).Milliseconds()
		result.Outcome, result.LatencyMs, result.CheckedAt = "ok", &latency, time.Now().UnixMilli()
		return result
	}
	result.Outcome = "noReply"
	return result
}
