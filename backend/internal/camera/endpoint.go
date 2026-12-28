// Package camera captures still images from a single RTSP video track.
package camera

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"unicode"

	"github.com/bluenviron/gortsplib/v5/pkg/base"
)

var (
	ErrEndpoint       = errors.New("invalid RTSP endpoint")
	ErrAccess         = errors.New("camera destination not allowed")
	ErrUnavailable    = errors.New("camera decoder unavailable")
	ErrConnection     = errors.New("camera connection failed")
	ErrAuthentication = errors.New("camera authentication failed")
	ErrCodec          = errors.New("H.264 or H.265 camera track required")
	ErrDecode         = errors.New("camera frame decode failed")
	ErrTimeout        = errors.New("camera frame timeout")
)

// ValidateEndpoint never resolves or contacts a host. Credentials are always
// supplied separately, including for cameras that support URL-based tokens.
func ValidateEndpoint(raw string) error {
	_, err := parseEndpoint(raw)
	return err
}

func parseEndpoint(raw string) (*base.URL, error) {
	u, err := base.ParseURL(raw)
	if err != nil || u.User != nil || strings.ContainsAny(raw, "?#") || strings.Contains(u.Path, "\\") ||
		strings.IndexFunc(u.Path, unicode.IsControl) >= 0 || strings.HasSuffix(u.Host, ":") {
		return nil, ErrEndpoint
	}
	if u.Port() != "" {
		if port, err := strconv.ParseUint(u.Port(), 10, 16); err != nil || port == 0 {
			return nil, ErrEndpoint
		}
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost") ||
		host == "metadata" || host == "metadata.google.internal" {
		return nil, ErrAccess
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if !allowedAddress(ip) {
			return nil, ErrAccess
		}
	} else if strings.ContainsAny(u.Hostname(), ":%") || strings.HasPrefix(u.Host, "[") {
		return nil, ErrEndpoint
	}
	return u, nil
}

func allowedAddress(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip.IsGlobalUnicast() && ip.Zone() == "" && ip != netip.MustParseAddr("100.100.100.200") &&
		ip != netip.MustParseAddr("fd00:ec2::254")
}

// Only connect to checked addresses of the configured host. Pin each TCP dial
// to a numeric IP, without handing the host to a second resolver or to FFmpeg.
func dialCamera(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil || network != "tcp" {
		return nil, ErrAccess
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil || len(ips) == 0 {
		return nil, ErrConnection
	}
	for _, ip := range ips {
		if !allowedAddress(ip) {
			return nil, ErrAccess
		}
	}
	for _, ip := range ips {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
		if err == nil {
			return conn, nil
		}
	}
	return nil, ErrConnection
}
