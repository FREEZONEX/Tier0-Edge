package printerdiag

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"

	"backend/fleet-agent/internal/hostnet"
)

const maxIPPResponse = 64 << 10

var errTLSHandshake = errors.New("printer TLS handshake failed")

// 请求体在本包中固定，不提供 IPP 动作或任意报文入口。
func attributeRequest(uri string) []byte {
	var buffer bytes.Buffer
	buffer.Write([]byte{1, 1, 0, 11, 0, 0, 0, 1, 1})
	writeAttribute(&buffer, 0x47, "attributes-charset", "utf-8")
	writeAttribute(&buffer, 0x48, "attributes-natural-language", "en")
	writeAttribute(&buffer, 0x45, "printer-uri", uri)
	writeAttribute(&buffer, 0x44, "requested-attributes", "printer-state")
	writeAttribute(&buffer, 0x44, "", "printer-state-reasons")
	buffer.WriteByte(3)
	return buffer.Bytes()
}

func writeAttribute(buffer *bytes.Buffer, tag byte, name, value string) {
	buffer.WriteByte(tag)
	var length [2]byte
	binary.BigEndian.PutUint16(length[:], uint16(len(name)))
	buffer.Write(length[:])
	buffer.WriteString(name)
	binary.BigEndian.PutUint16(length[:], uint16(len(value)))
	buffer.Write(length[:])
	buffer.WriteString(value)
}

func queryIPP(ctx context.Context, ad advertisement) (Printer, string) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	dialer := &net.Dialer{Timeout: 3 * time.Second, LocalAddr: &net.TCPAddr{IP: ad.localIP}}
	zone := ""
	if ad.ip.To4() == nil && ad.ip.IsLinkLocalUnicast() {
		zone = ad.iface.Name
		dialer.LocalAddr = &net.TCPAddr{IP: ad.localIP, Zone: zone}
	}
	address := ad.ip.String()
	if zone != "" {
		address += "%" + zone
	}
	endpoint := net.JoinHostPort(address, strconv.Itoa(ad.printer.Port))
	dialPinned := func(ctx context.Context, _, _ string) (net.Conn, error) {
		if outcome := linkState(ad); outcome != "ok" {
			if outcome == "unreachable" {
				return nil, syscall.ENETUNREACH
			}
			return nil, hostnet.ErrUnavailable
		}
		return dialer.DialContext(ctx, "tcp", endpoint)
	}
	transport := &http.Transport{
		Proxy:                  nil,
		DialContext:            dialPinned,
		TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout:    3 * time.Second,
		ResponseHeaderTimeout:  3 * time.Second,
		DisableKeepAlives:      true,
		DisableCompression:     true,
		MaxResponseHeaderBytes: 16 << 10,
	}
	if strings.HasPrefix(ad.printer.URI, "ipps:") {
		transport.DialTLSContext = func(ctx context.Context, network, address string) (net.Conn, error) {
			connection, err := dialPinned(ctx, network, address)
			if err != nil {
				return nil, err
			}
			secure := tls.Client(connection, &tls.Config{MinVersion: tls.VersionTLS12, ServerName: ad.printer.Host})
			handshakeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			if err = secure.HandshakeContext(handshakeCtx); err != nil {
				_ = connection.Close()
				if handshakeCtx.Err() != nil {
					return nil, handshakeCtx.Err()
				}
				return nil, fmt.Errorf("%w: %v", errTLSHandshake, err)
			}
			return secure, nil
		}
	}
	defer transport.CloseIdleConnections()
	return fetchAttributes(ctx, transport, ad.printer)
}

func fetchAttributes(ctx context.Context, transport http.RoundTripper, printer Printer) (Printer, string) {
	u, err := url.Parse(printer.URI)
	if err != nil || u.User != nil || (u.Scheme != "ipp" && u.Scheme != "ipps") {
		return Printer{}, "unavailable"
	}
	if u.Scheme == "ipps" {
		u.Scheme = "https"
	} else {
		u.Scheme = "http"
	}
	client := &http.Client{Transport: transport, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(attributeRequest(printer.URI)))
	if err != nil {
		return Printer{}, "unavailable"
	}
	request.Header.Set("Content-Type", "application/ipp")
	request.Header.Set("Accept", "application/ipp")
	response, err := client.Do(request)
	if err != nil {
		return Printer{}, classifyError(err)
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden || response.StatusCode == http.StatusProxyAuthRequired {
		return Printer{}, "authFailed"
	}
	if response.StatusCode != http.StatusOK {
		return Printer{}, "unavailable"
	}
	mediaType, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if err != nil || !strings.EqualFold(mediaType, "application/ipp") {
		return Printer{}, "unavailable"
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxIPPResponse+1))
	if err != nil {
		return Printer{}, classifyError(err)
	}
	if len(data) > maxIPPResponse {
		return Printer{}, "unavailable"
	}
	if outcome := parseAttributes(data, &printer); outcome != "ok" {
		return Printer{}, outcome
	}
	return printer, "ok"
}

func classifyError(err error) string {
	var certificate *tls.CertificateVerificationError
	var unknownAuthority x509.UnknownAuthorityError
	var hostname x509.HostnameError
	var recordHeader tls.RecordHeaderError
	if errors.Is(err, errTLSHandshake) || errors.As(err, &certificate) || errors.As(err, &unknownAuthority) || errors.As(err, &hostname) || errors.As(err, &recordHeader) {
		return "tlsError"
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return "timedOut"
	}
	var network net.Error
	if errors.As(err, &network) && network.Timeout() {
		return "timedOut"
	}
	if errors.Is(err, syscall.ECONNREFUSED) || nativeRefused(err) {
		return "refused"
	}
	if errors.Is(err, syscall.ENETUNREACH) || errors.Is(err, syscall.EHOSTUNREACH) || nativeUnreachable(err) {
		return "unreachable"
	}
	return "unavailable"
}

// 只提取打印机组中的两个只读属性，并严格检查边界与请求 ID。
func parseAttributes(data []byte, printer *Printer) string {
	if len(data) < 9 || !(data[0] == 1 || data[0] == 2) || binary.BigEndian.Uint32(data[4:8]) != 1 {
		return "unavailable"
	}
	status := binary.BigEndian.Uint16(data[2:4])
	if status == 0x0401 || status == 0x0402 || status == 0x0403 {
		return "authFailed"
	}
	if status > 0xff {
		return "unavailable"
	}
	group := byte(0)
	name := ""
	printer.State = "unknown"
	for offset := 8; offset < len(data); {
		tag := data[offset]
		offset++
		if tag == 3 {
			if offset != len(data) {
				return "unavailable"
			}
			return "ok"
		}
		if tag < 0x10 {
			if tag < 1 || tag > 5 {
				return "unavailable"
			}
			group = tag
			name = ""
			continue
		}
		if offset+2 > len(data) || group == 0 {
			return "unavailable"
		}
		nameLen := int(binary.BigEndian.Uint16(data[offset : offset+2]))
		offset += 2
		if nameLen > 255 || offset+nameLen+2 > len(data) {
			return "unavailable"
		}
		if nameLen > 0 {
			name = string(data[offset : offset+nameLen])
		}
		offset += nameLen
		valueLen := int(binary.BigEndian.Uint16(data[offset : offset+2]))
		offset += 2
		if offset+valueLen > len(data) || name == "" {
			return "unavailable"
		}
		value := data[offset : offset+valueLen]
		offset += valueLen
		if group != 4 {
			continue
		}
		switch name {
		case "printer-state":
			if tag != 0x23 || len(value) != 4 {
				return "unavailable"
			}
			switch binary.BigEndian.Uint32(value) {
			case 3:
				printer.State = "idle"
			case 4:
				printer.State = "processing"
			case 5:
				printer.State = "stopped"
			}
		case "printer-state-reasons":
			if tag != 0x44 || !safeText(string(value), 255) || len(printer.StateReasons) >= 32 {
				return "unavailable"
			}
			printer.StateReasons = append(printer.StateReasons, string(value))
		}
	}
	return "unavailable"
}
