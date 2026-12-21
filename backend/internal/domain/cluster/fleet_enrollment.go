package cluster

import (
	"backend/internal/fleetlink"
	"crypto/sha256"
	"encoding/hex"
	"net"
	"net/url"
	"strings"
	"time"
)

const enrollmentLifetime = 10 * time.Minute

func digest(raw []byte) string { sum := sha256.Sum256(raw); return hex.EncodeToString(sum[:]) }

// Enrollment proof signs these exact JSON fields in declaration order. It is
// domain-separated from MQTT tokens, overlay keys and later task credentials.
type FleetEnrollmentProof = fleetlink.EnrollmentProof
type FleetEnrollRequest struct {
	Proof     FleetEnrollmentProof `json:"proof"`
	Signature string               `json:"signature"`
}

func validateFleetEnrollmentEndpoint(endpoint string) error {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") || len(endpoint) > 2048 {
		return ErrInvalid
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return ErrInvalid
	}
	if ip := net.ParseIP(host); ip != nil && (ip.IsLoopback() || ip.IsUnspecified() || ip.IsMulticast() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast()) {
		return ErrInvalid
	}
	return nil
}
