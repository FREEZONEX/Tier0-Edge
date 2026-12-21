package opcuaruntime

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"backend/internal/domain/sourcestream"
	"github.com/stretchr/testify/require"
)

// baseRequest builds a request that passes validateClient.
func baseRequest() Request {
	return Request{
		SourceID: 7,
		Definition: sourcestream.SourceDefinition{
			Protocol: sourcestream.OPCUA,
			Endpoint: "opc.tcp://plc.local:4840",
			Role:     sourcestream.ClientRole,
			OPCUA: &sourcestream.OPCUAOptions{
				NodeIDs:            []string{"ns=2;s=demo"},
				SecurityMode:       "None",
				SecurityPolicy:     "None",
				SamplingIntervalMs: 1000,
			},
		},
	}
}

func TestValidateClient(t *testing.T) {
	largeSelection := make([]string, 10000)
	for i := range largeSelection {
		largeSelection[i] = "i=85"
	}
	tests := []struct {
		name       string
		collection bool
		mutate     func(*Request)
		code       string // empty means the request passes
	}{
		// Accepted requests, one per check and boundary.
		{name: "none configuration", collection: true},
		{name: "encrypted configuration", mutate: func(r *Request) {
			r.Definition.OPCUA.SecurityMode = "SignAndEncrypt"
			r.Definition.OPCUA.SecurityPolicy = "Basic256Sha256"
			r.Credential.Kind = "basic"
		}},
		{name: "sign configuration", mutate: func(r *Request) {
			r.Definition.OPCUA.SecurityMode = "Sign"
			r.Definition.OPCUA.SecurityPolicy = "Aes128_Sha256_RsaOaep"
			r.Credential.Kind = "custom"
		}},
		{name: "role may be omitted", mutate: func(r *Request) { r.Definition.Role = "" }},
		{name: "sampling interval upper bound", collection: true, mutate: func(r *Request) {
			r.Definition.OPCUA.SamplingIntervalMs = 3600000
		}},
		{name: "sampling interval ignored without collection", mutate: func(r *Request) {
			r.Definition.OPCUA.SamplingIntervalMs = 0
		}},
		{name: "large fixed point selection", collection: true, mutate: func(r *Request) {
			r.Definition.OPCUA.NodeIDs = largeSelection
		}},
		// The Node adapter only checked typeof and length, so an empty id passes.
		{name: "empty node id accepted", collection: true, mutate: func(r *Request) {
			r.Definition.OPCUA.NodeIDs = []string{""}
		}},
		{name: "node id below length limit", collection: true, mutate: func(r *Request) {
			r.Definition.OPCUA.NodeIDs = []string{strings.Repeat("a", 1023)}
		}},
		{name: "policy key Invalid is an enum key", mutate: func(r *Request) {
			r.Definition.OPCUA.SecurityMode = "Sign"
			r.Definition.OPCUA.SecurityPolicy = "Invalid"
		}},
		{name: "endpoint may carry a port and path", mutate: func(r *Request) {
			r.Definition.Endpoint = "opc.tcp://plc.local:4840/some/path"
		}},
		// The WHATWG URL lower-cases the scheme, so the Node adapter accepted
		// any spelling of opc.tcp.
		{name: "endpoint scheme case insensitive", mutate: func(r *Request) {
			r.Definition.Endpoint = "OPC.TCP://plc.local:4840"
		}},
		{name: "empty userinfo accepted like the JS falsy check", mutate: func(r *Request) {
			r.Definition.Endpoint = "opc.tcp://@plc.local"
		}},
		{name: "trailing query separator accepted like the JS empty search", mutate: func(r *Request) {
			r.Definition.Endpoint = "opc.tcp://plc.local?"
		}},
		{name: "trailing fragment separator accepted like the JS empty hash", mutate: func(r *Request) {
			r.Definition.Endpoint = "opc.tcp://plc.local#"
		}},
		{name: "credential kind absent", mutate: func(r *Request) {
			r.Credential.Kind = ""
		}},

		// Rejected requests, one per check.
		{name: "negative source id", mutate: func(r *Request) { r.SourceID = -1 }, code: codeProtocolFailed},
		{name: "protocol not opcua", mutate: func(r *Request) { r.Definition.Protocol = sourcestream.MQTT }, code: codeProtocolFailed},
		{name: "opcua config missing", mutate: func(r *Request) { r.Definition.OPCUA = nil }, code: codeProtocolFailed},
		{name: "role not client", mutate: func(r *Request) { r.Definition.Role = sourcestream.ServerRole }, code: codeProtocolFailed},
		{name: "endpoint scheme", mutate: func(r *Request) { r.Definition.Endpoint = "http://plc.local:4840" }, code: codeProtocolFailed},
		{name: "endpoint without host", mutate: func(r *Request) { r.Definition.Endpoint = "opc.tcp:" }, code: codeProtocolFailed},
		{name: "endpoint opaque host", mutate: func(r *Request) { r.Definition.Endpoint = "opc.tcp:plc.local" }, code: codeProtocolFailed},
		{name: "endpoint unparseable host", mutate: func(r *Request) { r.Definition.Endpoint = "opc.tcp://%.local" }, code: codeProtocolFailed},
		{name: "endpoint username", mutate: func(r *Request) { r.Definition.Endpoint = "opc.tcp://user@plc.local" }, code: codeProtocolFailed},
		{name: "endpoint password", mutate: func(r *Request) { r.Definition.Endpoint = "opc.tcp://:secret@plc.local" }, code: codeProtocolFailed},
		{name: "endpoint query", mutate: func(r *Request) { r.Definition.Endpoint = "opc.tcp://plc.local?node=1" }, code: codeProtocolFailed},
		{name: "endpoint fragment", mutate: func(r *Request) { r.Definition.Endpoint = "opc.tcp://plc.local#frag" }, code: codeProtocolFailed},
		{name: "node id at length limit", collection: true, mutate: func(r *Request) {
			r.Definition.OPCUA.NodeIDs = []string{strings.Repeat("a", 1024)}
		}, code: codeProtocolFailed},
		{name: "securityMode unknown", mutate: func(r *Request) { r.Definition.OPCUA.SecurityMode = "Encrypt" }, code: codeProtocolFailed},
		{name: "securityMode empty", mutate: func(r *Request) { r.Definition.OPCUA.SecurityMode = "" }, code: codeProtocolFailed},
		{name: "securityPolicy outside enum", mutate: func(r *Request) { r.Definition.OPCUA.SecurityPolicy = "Basic256Sha384" }, code: codeProtocolFailed},
		{name: "none mode with encrypted policy", mutate: func(r *Request) {
			r.Definition.OPCUA.SecurityMode = "None"
			r.Definition.OPCUA.SecurityPolicy = "Basic256Sha256"
		}, code: codeProtocolFailed},
		{name: "encrypted mode with none policy", mutate: func(r *Request) {
			r.Definition.OPCUA.SecurityMode = "Sign"
			r.Definition.OPCUA.SecurityPolicy = "None"
		}, code: codeProtocolFailed},
		{name: "sampling interval below range", collection: true, mutate: func(r *Request) {
			r.Definition.OPCUA.SamplingIntervalMs = 99
		}, code: codeProtocolFailed},
		{name: "sampling interval above range", collection: true, mutate: func(r *Request) {
			r.Definition.OPCUA.SamplingIntervalMs = 3600001
		}, code: codeProtocolFailed},
		{name: "credential kind unsupported", mutate: func(r *Request) { r.Credential.Kind = "oauth2" }, code: codeCredentialInvalid},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			request := baseRequest()
			if tc.mutate != nil {
				tc.mutate(&request)
			}
			definition, err := validateClient(request, tc.collection)
			if tc.code == "" {
				require.NoError(t, err)
				require.NotNil(t, definition)
				return
			}
			require.Error(t, err)
			var failure *Error
			require.True(t, errors.As(err, &failure))
			require.Equal(t, tc.code, failure.Code)
		})
	}
}

// TestValidateClientSamplingIntervalIntegral pins where the Node adapter's
// Number.isInteger check lands in Go: the typed field rejects fractional JSON
// at decode time.
func TestValidateClientSamplingIntervalIntegral(t *testing.T) {
	var request Request
	body := `{"sourceId":1,"definition":{"protocol":"opcua","endpoint":"opc.tcp://plc.local:4840",` +
		`"opcua":{"nodeIds":["i=85"],"securityMode":"None","securityPolicy":"None","samplingIntervalMs":100.5}}}`
	require.Error(t, json.Unmarshal([]byte(body), &request))
}

func TestSelectedNode(t *testing.T) {
	request := baseRequest()
	request.ResourceRef = "opcua:ns=2;s=demo"
	node, err := selectedNode(request, &request.Definition)
	require.NoError(t, err)
	require.NotNil(t, node)
	require.Equal(t, "ns=2;s=demo", node.String())
}

func TestSelectedNodeFailures(t *testing.T) {
	tests := []struct {
		name    string
		ref     string
		nodeIDs []string
		mutate  func(*Request)
		code    string
	}{
		{name: "prefix missing", ref: "ns=2;s=demo", code: codeProtocolFailed},
		{name: "prefix wrong", ref: "mqtt:ns=2;s=demo", code: codeProtocolFailed},
		{name: "node outside collection", ref: "opcua:ns=2;s=other", code: codeResourceScope},
		{name: "reference unparseable", ref: "opcua:ns=2", code: codeProtocolFailed},
		// node-opcua's resolveNodeId throws on text without a node id shape,
		// unlike gopcua's ParseNodeID which reads it as ns=0;s=<text>.
		{name: "reference unparseable garbage", ref: "opcua:garbage", code: codeProtocolFailed},
		{name: "reference numeric overflow", ref: "opcua:i=999999999999", code: codeProtocolFailed},
		// A stored id that fails to parse aborts the lookup even though a later
		// id would match, like the Node adapter's resolveNodeId throw.
		{name: "stored id unparseable", ref: "opcua:i=85", nodeIDs: []string{"ns=2", "i=85"}, code: codeProtocolFailed},
		{name: "stored id garbage", ref: "opcua:i=85", nodeIDs: []string{"garbage", "i=85"}, code: codeProtocolFailed},
		{name: "opcua config missing", ref: "opcua:ns=2;s=demo", mutate: func(r *Request) {
			r.Definition.OPCUA = nil
		}, code: codeProtocolFailed},
		// The empty reference and the empty stored id both resolve to the null
		// node id, so they match.
		{name: "null node id matches", ref: "opcua:", nodeIDs: []string{""}, code: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			request := baseRequest()
			request.ResourceRef = tc.ref
			if tc.nodeIDs != nil {
				request.Definition.OPCUA.NodeIDs = tc.nodeIDs
			}
			if tc.mutate != nil {
				tc.mutate(&request)
			}
			node, err := selectedNode(request, &request.Definition)
			if tc.code == "" {
				require.NoError(t, err)
				require.NotNil(t, node)
				require.Equal(t, "i=0", node.String())
				return
			}
			require.Nil(t, node)
			require.Error(t, err)
			var failure *Error
			require.True(t, errors.As(err, &failure))
			require.Equal(t, tc.code, failure.Code)
		})
	}
}
