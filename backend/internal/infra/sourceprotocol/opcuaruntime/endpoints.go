package opcuaruntime

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"

	"github.com/gopcua/opcua"
	"github.com/gopcua/opcua/ua"
)

// endpointSecurity reports the secure endpoint a Source should use. It reads
// endpoint descriptions only: no device session, no trust in the certificates
// found. gopcua's package-level GetEndpoints performs the discovery over an
// unencrypted channel and needs no client certificate, so unlike the Node
// adapter it writes no certificate files at all.
func endpointSecurity(ctx context.Context, endpoint string) (json.RawMessage, error) {
	expected, err := endpointIdentity(endpoint)
	if err != nil {
		return nil, fail(codeProtocolFailed)
	}
	if ctx.Err() != nil {
		return nil, fail(codeProtocolFailed)
	}
	endpoints, err := opcua.GetEndpoints(ctx, endpoint)
	if err != nil {
		return nil, failWith(codeDeviceConnectFailed, err)
	}
	for _, entry := range endpoints {
		if entry == nil {
			continue
		}
		identity, err := endpointIdentity(entry.EndpointURL)
		if err != nil || identity != expected {
			// An unparsable description never matches, like the try/catch did.
			continue
		}
		if entry.SecurityMode == ua.MessageSecurityModeSignAndEncrypt &&
			entry.SecurityPolicyURI == ua.SecurityPolicyURIBasic256Sha256 {
			return mustJSON(endpointSecurityWire{
				Endpoint:       endpoint,
				SecurityMode:   "SignAndEncrypt",
				SecurityPolicy: "Basic256Sha256",
			}), nil
		}
	}
	return nil, fail(codeSecurityUnsupported)
}

// endpointSecurityWire is the discovery result; the key order is the one the
// Node adapter stringified.
type endpointSecurityWire struct {
	Endpoint       string `json:"endpoint"`
	SecurityMode   string `json:"securityMode"`
	SecurityPolicy string `json:"securityPolicy"`
}

// endpointIdentity validates an opc.tcp address and reduces it to the host
// identity a GetEndpoints description is compared against: lower-case host,
// the port (default 4840) and the path (default /). The checks mirror the
// WHATWG URL getters the Node adapter used; net/url matches for all of them.
func endpointIdentity(value string) (string, error) {
	endpoint, err := url.Parse(value)
	if err != nil || !strings.EqualFold(endpoint.Scheme, "opc.tcp") || endpoint.Hostname() == "" ||
		hasUserInfo(endpoint) || endpoint.RawQuery != "" || endpoint.Fragment != "" {
		return "", errors.New("invalid OPC UA endpoint")
	}
	port := endpoint.Port()
	if port == "" {
		port = "4840"
	}
	path := endpoint.Path
	if path == "" {
		path = "/"
	}
	return strings.ToLower(endpoint.Hostname()) + ":" + port + path, nil
}
