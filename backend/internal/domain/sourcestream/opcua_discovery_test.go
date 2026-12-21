package sourcestream

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOPCUADiscoveryRuleScopeAndApproval(t *testing.T) {
	source := opcuaSource()
	source.OPCUA.NodeIDs = nil
	refs := []string{"opcua:ns=2;s=Line"}
	rule := OPCUADiscoveryRule{Root: "ns=2;s=Line", NamespaceURI: "urn:test:line", Prefix: "Temp", AutoInclude: true, IntervalMs: 1000, ValueType: "number"}
	parse := func(s SourceDefinition, rule OPCUADiscoveryRule, resources []string) (SourceDefinition, error) {
		raw, err := json.Marshal(rule)
		require.NoError(t, err)
		return programAcquiredSource(s, resources, map[string]json.RawMessage{"discovery": raw})
	}
	automatic, err := parse(source, rule, refs)
	require.NoError(t, err)
	require.Nil(t, automatic.WatchDiscovery.Approved)
	require.True(t, automatic.WatchDiscovery.AutoInclude)
	rule.Recursive = true
	for _, method := range []string{"poll", "subscribe", "write"} {
		raw, err := json.Marshal(rule)
		require.NoError(t, err)
		mode, err := json.Marshal(method)
		require.NoError(t, err)
		watch, err := programAcquiredSource(source, refs, map[string]json.RawMessage{"discovery": raw, "method": mode})
		if method == "write" {
			require.Error(t, err)
			continue
		}
		require.NoError(t, err)
		require.True(t, watch.WatchDiscovery.Recursive)
		require.Equal(t, method, watch.WatchMethod)
	}
	for _, valueType := range []string{"i=1", "i=8", "i=10", "i=13"} {
		rule.ValueType = valueType
		watch, err := parse(source, rule, refs)
		require.NoError(t, err)
		require.Equal(t, valueType, watch.WatchDiscovery.ValueType)
	}
	rule.ValueType = "i=9"
	_, err = parse(source, rule, refs)
	require.Error(t, err)
	rule.ValueType = "declared"
	_, err = parse(source, rule, refs)
	require.Error(t, err)
	declared, err := json.Marshal(rule)
	require.NoError(t, err)
	_, err = programAcquiredSource(source, refs, map[string]json.RawMessage{"discovery": declared, "pointSchema": json.RawMessage("true")})
	require.NoError(t, err)
	rule.ValueType = "number"
	rule.AutoInclude = false
	rule.Approved = []string{}
	confirmed, err := parse(source, rule, refs)
	require.NoError(t, err)
	require.NotNil(t, confirmed.WatchDiscovery.Approved)
	require.Nil(t, source.WatchDiscovery)
	_, err = parse(source, rule, []string{"opcua:ns=2;s=Other"})
	require.Error(t, err)
	restricted := source.Connection()
	restricted.OPCUA.NodeIDs = []string{"ns=2;s=Temp1"}
	_, err = parse(restricted, rule, refs)
	require.Error(t, err)
	_, err = programAcquiredSource(restricted, refs, map[string]json.RawMessage{"pointIdentity": json.RawMessage("true")})
	require.Error(t, err)
	_, err = programAcquiredSource(restricted, refs, map[string]json.RawMessage{"pointSchema": json.RawMessage("true")})
	require.Error(t, err)
	restricted.OPCUA.NodeIDs = []string{"i=85"}
	enriched, err := programAcquiredSource(restricted, []string{"opcua:ns=0;i=85"}, map[string]json.RawMessage{"pointSchema": json.RawMessage("true")})
	require.NoError(t, err)
	require.True(t, enriched.WatchPointSchema)
	require.False(t, restricted.WatchPointSchema)
	rule.Approved = []string{"point", "point"}
	_, err = parse(source, rule, refs)
	require.Error(t, err)
}

func TestManualPointNamespaceScope(t *testing.T) {
	source := opcuaSource()
	source.OPCUA.NodeIDs = nil
	refs := []string{"opcua:i=72", "opcua:ns=4;s=motor;rpm"}
	hints := map[string]json.RawMessage{"pointIdentity": json.RawMessage("true"), "namespaceUris": json.RawMessage(`{"0":"urn:standard","4":"urn:motors"}`)}
	watch, err := programAcquiredSource(source, refs, hints)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"0": "urn:standard", "4": "urn:motors"}, watch.WatchNamespaceURIs)
	require.False(t, watch.WatchNamespacePinned)
	require.Nil(t, source.WatchNamespaceURIs)

	source.OPCUA.NodeIDs = []string{"ns=4;s=motor;rpm", "ns=0;i=72"}
	watch, err = programAcquiredSource(source, refs, hints)
	require.NoError(t, err)
	require.True(t, watch.WatchNamespacePinned)
	source.OPCUA.NodeIDs = []string{"ns=4;s=motor;rpm"}
	_, err = programAcquiredSource(source, refs, hints)
	require.Error(t, err)

	source.OPCUA.NodeIDs = nil
	for _, raw := range []string{`{}`, `null`, `[]`, `{"0":"urn:standard"}`, `{"0":"urn:standard","4":"  "}`, `{"0":"urn:standard","4":"urn:motors","2":"unused"}`} {
		hints["namespaceUris"] = json.RawMessage(raw)
		_, err := programAcquiredSource(source, refs, hints)
		require.Error(t, err, raw)
	}
	_, err = programAcquiredSource(source, refs[:1], map[string]json.RawMessage{"namespaceUris": json.RawMessage(`{"0":"urn:standard"}`)})
	require.Error(t, err, "namespace resolution requires an explicit point-identity watch")
}
