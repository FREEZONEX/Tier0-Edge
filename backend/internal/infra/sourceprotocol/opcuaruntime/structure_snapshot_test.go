package opcuaruntime

import (
	"errors"
	"testing"

	"github.com/gopcua/opcua/ua"
	"github.com/stretchr/testify/require"
)

func TestStructureSnapshotUsesDeclaredIdentityAndScope(t *testing.T) {
	s := newFakeWatchSession()
	rule := discoveryRule()
	body := discoveryBody(rule, true)
	addDiscoveryRoot(s, rule.Root)
	const id = "ns=1;s=probe"
	addChild(s, rule.Root, id, "Temperature", nodeAttributes("Temperature"))
	original, err := structureSnapshot(t.Context(), s, &body)
	require.NoError(t, err)
	require.Len(t, original, 1)
	require.True(t, original[0].Matches)
	s.attributes[id] = nodeAttributes("Air")
	s.attributes[id][ua.AttributeIDDataType] = variantDataValue(ua.NewNumericNodeID(0, 12))
	current, err := structureSnapshot(t.Context(), s, &body)
	require.NoError(t, err)
	require.Len(t, current, 1)
	require.Equal(t, original[0].Key, current[0].Key)
	require.False(t, current[0].Matches)
	require.Equal(t, "Air", current[0].Name)
	require.Equal(t, "String", current[0].Type)
	require.NotEqual(t, original[0].Signature, current[0].Signature)
	delete(s.attributes, rule.Root)
	_, err = structureSnapshot(t.Context(), s, &body)
	require.Error(t, err)
	body.Discovery = nil
	body.Definition = *watchDefinition("ns=7;s=probe")
	body.NamespaceURIs = map[string]string{"7": "urn:test"}
	fixed, err := structureSnapshot(t.Context(), s, &body)
	require.NoError(t, err)
	require.Equal(t, original[0].Key, fixed[0].Key)
	delete(s.attributes, id)
	empty, err := structureSnapshot(t.Context(), s, &body)
	require.NoError(t, err)
	require.Empty(t, empty)
	s.namespaceErr = errors.New("offline")
	_, err = structureSnapshot(t.Context(), s, &body)
	require.Error(t, err)
}
