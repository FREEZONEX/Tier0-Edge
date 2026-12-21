package opcuaruntime

import (
	"net/url"
	"strings"

	"backend/internal/domain/sourcestream"
	"github.com/gopcua/opcua/ua"
)

const (
	minSamplingIntervalMs = 100
	maxSamplingIntervalMs = 3600000
)

// securityModes are the MessageSecurityMode names the Node adapter accepted.
var securityModes = map[string]bool{"None": true, "Sign": true, "SignAndEncrypt": true}

// securityPolicies lists the SecurityPolicy enum keys of node-opcua 2.186.17
// (node-opcua-secure-channel source/security_policy.ts). The lookup is by key,
// not URI value, exactly like the Node adapter's SecurityPolicy[policy]
// expression; string enums have no reverse mapping, so "Invalid" is accepted.
var securityPolicies = map[string]bool{
	"Invalid":               true,
	"None":                  true,
	"Basic128":              true,
	"Basic192":              true,
	"Basic192Rsa15":         true,
	"Basic256Rsa15":         true,
	"Basic256Sha256":        true,
	"Aes128_Sha256_RsaOaep": true,
	"Aes256_Sha256_RsaPss":  true,
	"PubSub_Aes128_CTR":     true,
	"PubSub_Aes256_CTR":     true,
	"Basic128Rsa15":         true,
	"Basic256":              true,
}

// validateClient checks a client-role request the way the Node adapter did.
// collection is set for watch and invoke, which need node identifiers.
func validateClient(body Request, collection bool) (*sourcestream.SourceDefinition, error) {
	definition := &body.Definition
	config := definition.OPCUA
	if body.SourceID < 0 || definition.Protocol != sourcestream.OPCUA || config == nil ||
		(definition.Role != "" && definition.Role != sourcestream.ClientRole) {
		return nil, fail(codeProtocolFailed)
	}
	if err := config.ValidateClientTuning(); err != nil {
		return nil, failWith(codeProtocolFailed, err)
	}
	// The Node adapter parsed with the WHATWG URL and checked its getters;
	// net/url matches for the properties that were checked, except that a
	// trailing '?' or '#' is dropped by both parsers and therefore accepted,
	// and that WHATWG lower-cases the scheme while net/url keeps its case.
	endpoint, err := url.Parse(definition.Endpoint)
	if err != nil || !strings.EqualFold(endpoint.Scheme, "opc.tcp") || endpoint.Hostname() == "" ||
		hasUserInfo(endpoint) || endpoint.RawQuery != "" || endpoint.Fragment != "" {
		return nil, fail(codeProtocolFailed)
	}
	if collection {
		// A single over-length entry rejects the whole list, as the Node
		// adapter's every() did.
		for _, id := range config.NodeIDs {
			if len(id) > sourcestream.MaxOPCUANodeIDBytes {
				return nil, fail(codeProtocolFailed)
			}
		}
	}
	if !securityModes[config.SecurityMode] || !securityPolicies[config.SecurityPolicy] {
		return nil, fail(codeProtocolFailed)
	}
	if (config.SecurityMode == "None") != (config.SecurityPolicy == "None") {
		return nil, fail(codeProtocolFailed)
	}
	// The integrality of samplingIntervalMs is carried by the typed field.
	if collection && (config.SamplingIntervalMs < minSamplingIntervalMs || config.SamplingIntervalMs > maxSamplingIntervalMs) {
		return nil, fail(codeProtocolFailed)
	}
	if body.Credential.Kind != "" && body.Credential.Kind != "basic" && body.Credential.Kind != "custom" {
		return nil, fail(codeCredentialInvalid)
	}
	return definition, nil
}

// selectedNode resolves the resource a watch or invoke targets.
func selectedNode(body Request, definition *sourcestream.SourceDefinition) (*ua.NodeID, error) {
	if !strings.HasPrefix(body.ResourceRef, "opcua:") {
		return nil, fail(codeProtocolFailed)
	}
	target, err := parseNodeID(strings.TrimPrefix(body.ResourceRef, "opcua:"))
	if err != nil {
		return nil, failWith(codeProtocolFailed, err)
	}
	// Unreachable after validateClient, but the Node adapter's dereference of
	// the config surfaced as a generic failure rather than a panic.
	if definition == nil || definition.OPCUA == nil {
		return nil, fail(codeProtocolFailed)
	}
	for _, id := range definition.OPCUA.NodeIDs {
		// A stored id that fails to parse aborts the lookup with a protocol
		// failure, as the Node adapter's resolveNodeId throw did.
		candidate, err := parseNodeID(id)
		if err != nil {
			return nil, failWith(codeProtocolFailed, err)
		}
		if candidate.Equal(target) {
			return target, nil
		}
	}
	return nil, fail(codeResourceScope)
}

// hasUserInfo reports credentials in the endpoint authority. The Node adapter
// compared username and password with falsy checks, so only a non-empty name
// or password rejects; an explicitly empty userinfo ("opc.tcp://@host") is
// accepted.
func hasUserInfo(u *url.URL) bool {
	if u.User == nil {
		return false
	}
	if u.User.Username() != "" {
		return true
	}
	password, _ := u.User.Password()
	return password != ""
}
