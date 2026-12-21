package config

import (
	"fmt"
	"net/netip"
	"strings"
)

// PrepareTrustedProxies validates the ingress settings before any server starts.
func (c *GatewayConf) PrepareTrustedProxies(requireNetworks bool) error {
	if c.TrustedProxyCIDRs == "" {
		if requireNetworks && c.TrustProxyHeaders {
			return fmt.Errorf("K3s proxy header trust requires GATEWAY_TRUSTED_PROXY_CIDRS")
		}
		return nil
	}

	var networks []netip.Prefix
	for _, value := range strings.Split(c.TrustedProxyCIDRs, ",") {
		prefix, err := netip.ParsePrefix(strings.TrimSpace(value))
		if err != nil || prefix.Bits() == 0 || prefix.Addr().Is4In6() {
			return fmt.Errorf("GATEWAY_TRUSTED_PROXY_CIDRS requires explicit IPv4 or IPv6 subnets")
		}
		networks = append(networks, prefix.Masked())
	}
	c.trustedProxyNetworks = networks
	c.TrustProxyHeaders = true
	return nil
}

func (c GatewayConf) TrustedProxyNetworks() []netip.Prefix {
	return c.trustedProxyNetworks
}
