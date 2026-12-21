package sourcestream

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOPCUAPointOptionsApplyOnlyToTheBoundStreamAndPoint(t *testing.T) {
	doc := `{"name":"test","sources":[{"alias":"points","sourceId":"9","configRevision":1,"resources":["opcua:ns=3;s=泵温"]}],
"script":{"code":"module.exports=()=>{}","timeoutMs":1000},"extensions":{"opcuaPointOptions":{"sourceId":"9",
"points":{"[\"urn:工厂\",\"s=泵温\"]":{"name":"用户别名","output":0}}}}}`
	var loaded StreamDefinition
	require.NoError(t, json.Unmarshal([]byte(doc), &loaded))
	event := json.RawMessage(`{"namespaceUri":"urn:工厂","nodeId":"ns=45;s=泵温","good":true}`)
	require.JSONEq(t, `{"opcuaPoint":{"name":"用户别名","output":0}}`, string(loaded.pointContext("9", event, map[string]any{})))
	require.JSONEq(t, `{}`, string(loaded.pointContext("8", event, map[string]any{})))
	require.JSONEq(t, `{}`, string(loaded.pointContext("9", json.RawMessage(`{"namespaceUri":"urn:工厂","nodeId":"ns=3;s=泵压"}`), map[string]any{})))
	var other StreamDefinition
	require.JSONEq(t, `{}`, string(other.pointContext("9", event, map[string]any{})))
}
