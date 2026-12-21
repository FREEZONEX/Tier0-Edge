package unsv2

import (
	"backend/internal/domain/sourcestream"
	"encoding/json"
	"testing"

	testrequire "github.com/stretchr/testify/require"
)

func TestValidateResourceRequestAllowsFieldbusConnectionOnlySources(t *testing.T) {
	op, ok := FindResourceOperation("sourceDocumentCreate")
	testrequire.True(t, ok)

	cases := []struct {
		name string
		body string
	}{
		{
			name: "s7",
			body: `{"document":{"name":"QA S7 PLC","description":"","protocol":"s7","endpoint":"s7://127.0.0.1:102","runtimeLocation":"local","s7":{"rack":0,"slot":1}}}`,
		},
		{
			name: "portable S7",
			body: `{"document":{"name":"QA S7 PLC","protocol":"s7","endpoint":"tcp://127.0.0.1:102","runtimeLocation":"local","industrial":{"rack":0,"slot":1,"points":[{"id":"current","address":"DB1:0","count":4}]}}}`,
		},
		{
			name: "knxnet-ip",
			body: `{"document":{"name":"QA KNX GW","description":"","protocol":"knxnet-ip","endpoint":"knxnet-ip://127.0.0.1:3671","runtimeLocation":"local","knx":{"individualAddress":"1.1.1"}}}`,
		},
		{
			name: "portable KNX",
			body: `{"document":{"name":"QA KNX GW","protocol":"knxnet-ip","endpoint":"udp://127.0.0.1:3671","runtimeLocation":"local","industrial":{"points":[{"id":"switch","address":"1/2/3"}]}}}`,
		},
		{
			name: "bacnet-ip",
			body: `{"document":{"name":"QA BACnet HVAC","description":"","protocol":"bacnet-ip","endpoint":"bacnet-ip://127.0.0.1:47808","runtimeLocation":"local","bacnet":{"deviceInstance":1001}}}`,
		},
		{
			name: "portable SNMP authPriv",
			body: `{"document":{"name":"Portable SNMP","protocol":"snmp","endpoint":"udp://switch.example:161","runtimeLocation":"local","industrial":{"securityName":"reader","securityLevel":"authPriv","points":[{"id":"uptime","address":"1.3.6.1.2.1.1.3.0"}]}},"credentials":{"kind":"custom","values":{"username":"reader","authPassphrase":"test-auth","privPassphrase":"test-privacy"}},"idempotencyKey":"snmp-portable-fixture"}`,
		},
		{
			name: "snmp",
			body: `{"document":{"name":"QA SNMP switch","protocol":"snmp","endpoint":"udp://127.0.0.1:161","runtimeLocation":"local","snmp":{"authProtocol":"sha256","pollIntervalMs":1000,"points":[{"id":"uptime","oid":".1.3.6.1.2.1.1.3.0","unit":"ticks"}]}},"credentials":{"kind":"custom","values":{"username":"test","authPassphrase":"test-auth","privPassphrase":"test-privacy"}},"idempotencyKey":"snmp-fixture"}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fields, err := validateResourceRequest(op, []byte(tc.body))
			testrequire.NoError(t, err)
			testrequire.Contains(t, fields, "document")
		})
	}

	// Missing matching protocol config object must still be rejected by schema validation.
	_, err := validateResourceRequest(op, []byte(`{"document":{"name":"Bad S7","description":"","protocol":"s7","endpoint":"s7://127.0.0.1:102","runtimeLocation":"local"}}`))
	testrequire.Error(t, err)
}

// The browser creates a connection and credentials atomically before any Stream exists.
func TestValidateResourceRequestSQLConnectionWithoutQuery(t *testing.T) {
	op, ok := FindResourceOperation("sourceDocumentCreate")
	testrequire.True(t, ok)
	for _, endpoint := range []string{"postgresql://db:5432/plant", "mysql://db:3306/plant", "sqlserver://db:1433/plant"} {
		body := `{"document":{"name":"Plant","protocol":"edge-sql","endpoint":"` + endpoint + `","runtimeLocation":"local","sql":{"tlsMode":"verify-full"}},"credentials":{"kind":"basic","username":"reader","secret":"example"},"idempotencyKey":"sql-connection-test"}`
		_, err := validateResourceRequest(op, []byte(body))
		testrequire.NoError(t, err)
	}
}

func TestPortableIndustrialDocumentPreservesTypedPointOptions(t *testing.T) {
	op, ok := FindResourceOperation("sourceDocumentCreate")
	testrequire.True(t, ok)
	cases := []struct{ original, legacy, canonical string }{
		{`{"name":"PLC","protocol":"s7","endpoint":"s7://plc:102","runtimeLocation":"local","s7":{"rack":0,"slot":1,"points":[{"id":"level","area":"db","dbNumber":1,"start":8,"size":4,"dataType":"float32","writable":true}]}}`, "s7", "industrial"},
		{`{"name":"KNX","protocol":"knxnet-ip","endpoint":"knxnet-ip://knx:3671","runtimeLocation":"local","knx":{"individualAddress":"1.1.1","points":[{"id":"level","groupAddress":"1/2/3","dpt":"9.001"}]}}`, "knx", "industrial"},
		{`{"name":"Switch","protocol":"snmp","endpoint":"udp://switch:161","runtimeLocation":"local","snmp":{"authProtocol":"sha256","points":[{"id":"level","oid":"1.3.6","writeType":"integer"}]}}`, "snmp", "industrial"},
		{`{"name":"BACnet","protocol":"bacnet-ip","endpoint":"bacnet-ip://bacnet:47808","runtimeLocation":"local","bacnet":{"deviceInstance":7,"points":[{"id":"old-id","objectType":1,"instance":5,"property":88,"writable":true}]}}`, "bacnet", "bacnet"},
	}
	for _, tc := range cases {
		t.Run(tc.legacy, func(t *testing.T) {
			wire := portableIndustrialDocument([]byte(tc.original))
			if tc.legacy != tc.canonical {
				testrequire.NotContains(t, string(wire), `"`+tc.legacy+`":`)
			}
			testrequire.Contains(t, string(wire), `"`+tc.canonical+`":`)
			testrequire.Contains(t, string(wire), legacyIndustrialExtension)
			_, err := validateResourceRequest(op, []byte(`{"document":`+string(wire)+`}`))
			testrequire.NoError(t, err)
			restored, err := nativeIndustrialDocument(wire)
			testrequire.NoError(t, err)
			testrequire.JSONEq(t, tc.original, string(restored))
		})
	}
}

func TestNativeRuntimeRevisionStringKeepsInt64(t *testing.T) {
	op, ok := FindResourceOperation("sourceDocumentUpdate")
	testrequire.True(t, ok)
	fields, err := validateResourceRequest(op, []byte(`{"id":"9007199254740993","expectedRevision":"9223372036854775807","patch":{"name":"renamed"}}`))
	testrequire.NoError(t, err)
	testrequire.EqualValues(t, int64(9223372036854775807), nativeRevision(fields))
	view, err := runtimeOperationResult(map[string]any{"revision": nativeRevision(fields), "id": int64(9007199254740993)}, nil)
	testrequire.NoError(t, err)
	projectRuntimeState("sourceDocumentGet", view)
	testrequire.Equal(t, map[string]any{"id": "9007199254740993", "revision": "9223372036854775807"}, view)
}

func TestEtherCATCatalogAndDocument(t *testing.T) {
	op, ok := FindResourceOperation("sourceDocumentCreate")
	testrequire.True(t, ok)
	for _, entry := range sourceProtocolCatalog(nil)["list"].([]map[string]any) {
		if entry["protocol"] != "ethercat" {
			continue
		}
		testrequire.Equal(t, []string{"health", "receive"}, entry["operations"])
		doc := entry["document"].(sourcestream.SourceDefinition)
		doc.Name = "CoE"
		testrequire.Equal(t, "ethercat://local/0", doc.Endpoint)
		testrequire.NoError(t, doc.Validate())
		testrequire.True(t, doc.Supports(sourcestream.Publish))
		testrequire.False(t, doc.Supports(sourcestream.Subscribe))
		check := func() error {
			body, err := json.Marshal(map[string]any{"document": doc})
			testrequire.NoError(t, err)
			_, err = validateResourceRequest(op, body)
			return err
		}
		testrequire.NoError(t, check())
		doc.Industrial = json.RawMessage(`{"points":[{"id":"output","address":"1:0x7000:1:uint16","writable":true}]}`)
		testrequire.Error(t, doc.Validate())
		testrequire.Error(t, check())
		return
	}
	t.Fatal("EtherCAT missing from catalog")
}
