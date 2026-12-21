package opcdaruntime

import (
	"strings"

	"github.com/oiweiwei/go-msrpc/dcerpc"
	"github.com/oiweiwei/go-msrpc/msrpc/dcetypes"
	"github.com/oiweiwei/go-msrpc/msrpc/dcom"
)

// tcpEndpointOptions uses the server-provided TCP ports while reusing the
// configured target host. Windows OXID bindings may advertise only an IPv6 or
// unresolvable machine address even when the requested endpoint is IPv4.
func tcpEndpointOptions(bindings *dcom.DualStringArray, host string) []dcerpc.Option {
	if bindings == nil {
		return nil
	}
	host = strings.TrimSpace(host)
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		host = "[" + host + "]"
	}
	var fallback string
	for _, binding := range bindings.GetStringBindings() {
		if binding == nil || int(binding.TowerID) != int(dcetypes.ProtocolTCP) {
			continue
		}
		raw := binding.String()
		parsed, err := dcerpc.ParseStringBinding(raw)
		if err != nil {
			if fallback == "" {
				fallback = raw
			}
			continue
		}
		if host != "" && parsed.Endpoint != "" {
			parsed.NetworkAddress = host
		}
		return []dcerpc.Option{dcerpc.WithEndpoint(parsed.String())}
	}
	if fallback != "" {
		return []dcerpc.Option{dcerpc.WithEndpoint(fallback)}
	}
	return nil
}
