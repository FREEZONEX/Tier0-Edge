package opcuaruntime

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"backend/internal/domain/sourcestream"
	"github.com/gopcua/opcua/ua"
	"github.com/stretchr/testify/require"
)

// invokeBody builds an invoke request for a client definition covering the
// node ids the tests target.
func invokeBody(resourceRef string, input map[string]any) Request {
	return Request{
		SourceID:    1,
		ResourceRef: resourceRef,
		Input:       input,
		Definition: sourcestream.SourceDefinition{
			Protocol: sourcestream.OPCUA,
			Role:     sourcestream.ClientRole,
			Endpoint: "opc.tcp://127.0.0.1:4840",
			OPCUA: &sourcestream.OPCUAConnection{
				NodeIDs: []string{"ns=1;s=Level", "ns=1;s=Reset"},
			},
		},
	}
}

// levelNode scripts the attribute reads and property browse of the variable
// describe performs for the Level node, plus its engineering unit read.
func levelNode(s *sessionReplay) {
	node := describedVariableNode()
	node.pushDescribe(s, false)
	s.browseQ.push(goodBrowse())
}

// timestampedValue scripts a process value read with a source timestamp.
func timestampedValue(status ua.StatusCode, value any, source time.Time) *ua.DataValue {
	variant, err := ua.NewVariant(value)
	if err != nil {
		panic(err)
	}
	return &ua.DataValue{
		EncodingMask:    ua.DataValueValue | ua.DataValueSourceTimestamp,
		Value:           variant,
		Status:          status,
		SourceTimestamp: source,
	}
}

func TestInvokeReadSuccess(t *testing.T) {
	source := time.Date(2026, 10, 1, 1, 2, 3, 0, time.UTC)
	s := newSessionReplay([]string{"http://opcfoundation.org/UA/", "urn:test&<demo>"})
	s.readQ.push([]*ua.DataValue{timestampedValue(ua.StatusOK, 21.5, source)})
	levelNode(s)
	body := invokeBody("opcua:ns=1;s=Level", map[string]any{"operation": "read"})
	result, err := invoke(context.Background(), s, &body.Definition, body)
	require.NoError(t, err)
	// The payload keeps the Node adapter's field order, its null timestamps
	// and its raw <, & spellings: no HTML escaping anywhere.
	require.Equal(t,
		`{"value":21.5,"sourceTimestamp":"2026-10-01T01:02:03.000Z","serverTimestamp":null,`+
			`"statusCode":"Good","statusMessage":"The operation succeeded.","good":true,`+
			`"receipt":"response-received","deviceExecuted":false,`+
			`"namespaceUri":"urn:test&<demo>","engineeringUnit":null}`,
		string(result))
}

func TestInvokeReadSurvivesBadProcessQuality(t *testing.T) {
	source := time.Date(2026, 10, 1, 1, 2, 3, 0, time.UTC)
	s := newSessionReplay([]string{"http://opcfoundation.org/UA/", "urn:test:demo"})
	s.readQ.push([]*ua.DataValue{timestampedValue(ua.StatusBadSensorFailure, 42.5, source)})
	levelNode(s)
	body := invokeBody("opcua:ns=1;s=Level", map[string]any{"operation": "read"})
	result, err := invoke(context.Background(), s, &body.Definition, body)
	require.NoError(t, err)
	require.Equal(t,
		`{"value":42.5,"sourceTimestamp":"2026-10-01T01:02:03.000Z","serverTimestamp":null,`+
			`"statusCode":"BadSensorFailure",`+
			`"statusMessage":"There has been a failure in the sensor from which the value is derived by the device/data source.",`+
			`"good":false,"receipt":"response-received","deviceExecuted":false,`+
			`"namespaceUri":"urn:test:demo","engineeringUnit":null}`,
		string(result))
}

func TestInvokeReadValueMatchesJSONValue(t *testing.T) {
	cases := []struct {
		name  string
		value any
	}{
		{"double", 21.5},
		{"int64", int64(42)},
		{"uint64", uint64(1)},
		{"boolean", true},
		{"string", "ready"},
		{"double array", []float64{1.5, 2.5}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newSessionReplay([]string{"http://opcfoundation.org/UA/"})
			s.readQ.push([]*ua.DataValue{replayValue(tc.value)})
			levelNode(s)
			body := invokeBody("opcua:ns=1;s=Level", map[string]any{"operation": "read"})
			result, err := invoke(context.Background(), s, &body.Definition, body)
			require.NoError(t, err)
			var decoded invokeReadResult
			require.NoError(t, json.Unmarshal(result, &decoded))
			variant, err := ua.NewVariant(tc.value)
			require.NoError(t, err)
			require.Equal(t, string(jsonValue(variant).(json.RawMessage)), string(decoded.Value))
		})
	}
	t.Run("a value the wire did not carry stays null", func(t *testing.T) {
		s := newSessionReplay([]string{"http://opcfoundation.org/UA/"})
		s.readQ.push([]*ua.DataValue{{Value: &ua.Variant{}, Status: ua.StatusOK}})
		levelNode(s)
		body := invokeBody("opcua:ns=1;s=Level", map[string]any{"operation": "read"})
		result, err := invoke(context.Background(), s, &body.Definition, body)
		require.NoError(t, err)
		var decoded invokeReadResult
		require.NoError(t, json.Unmarshal(result, &decoded))
		require.Equal(t, "null", string(decoded.Value))
	})
}

func TestInvokeReadDescribesFailures(t *testing.T) {
	t.Run("a bad display name status fails the read", func(t *testing.T) {
		s := newSessionReplay([]string{"http://opcfoundation.org/UA/"})
		s.readQ.push([]*ua.DataValue{replayValue(1.0)})
		node := describedVariableNode()
		node.name = replayStatus(ua.StatusBadOutOfMemory)
		node.pushDescribe(s, false)
		body := invokeBody("opcua:ns=1;s=Level", map[string]any{"operation": "read"})
		_, err := invoke(context.Background(), s, &body.Definition, body)
		var status ua.StatusCode
		require.ErrorAs(t, err, &status)
		require.Equal(t, "BadOutOfMemory", statusName(status))
	})
	t.Run("a short process value read fails unwrapped", func(t *testing.T) {
		s := newSessionReplay([]string{"http://opcfoundation.org/UA/"})
		s.readQ.push(nil)
		body := invokeBody("opcua:ns=1;s=Level", map[string]any{"operation": "read"})
		_, err := invoke(context.Background(), s, &body.Definition, body)
		require.Error(t, err)
		var failure *Error
		require.NotErrorAs(t, err, &failure)
	})
}

func TestInvokeWriteSuccess(t *testing.T) {
	s := newSessionReplay([]string{})
	s.readQ.push([]*ua.DataValue{replayValue(ua.NewNumericNodeID(0, 11))})
	s.writeQ.push(ua.StatusOK)
	body := invokeBody("opcua:ns=1;s=Level", map[string]any{"operation": "write", "value": 32.5})
	result, err := invoke(context.Background(), s, &body.Definition, body)
	require.NoError(t, err)
	require.Equal(t,
		`{"receipt":"operation-accepted","deviceExecuted":false,"statusCode":"Good"}`,
		string(result))
	require.Len(t, s.reads, 1)
	require.Len(t, s.reads[0], 1)
	require.EqualValues(t, ua.AttributeIDDataType, s.reads[0][0].AttributeID)
	require.Len(t, s.writes, 1)
	write := s.writes[0]
	require.True(t, write.NodeID.Equal(ua.NewStringNodeID(1, "Level")))
	require.EqualValues(t, ua.AttributeIDValue, write.AttributeID)
	require.EqualValues(t, ua.DataValueValue, write.Value.EncodingMask)
	require.Equal(t, ua.TypeIDDouble, write.Value.Value.Type())
	require.Equal(t, 32.5, write.Value.Value.Value())
}

func TestInvokeWriteKeepsDeclaredTypes(t *testing.T) {
	cases := []struct {
		name     string
		dataType uint32
		value    any
		typeID   ua.TypeID
		goValue  any
	}{
		{"boolean", 1, true, ua.TypeIDBoolean, true},
		{"byte", 3, float64(7), ua.TypeIDByte, byte(7)},
		{"int32", 6, float64(-3), ua.TypeIDInt32, int32(-3)},
		{"int32 truncates a fraction like parseInt", 6, 3.5, ua.TypeIDInt32, int32(3)},
		{"int64", 8, float64(42), ua.TypeIDInt64, int64(42)},
		{"string", 12, "ready", ua.TypeIDString, "ready"},
		{"byte string", 15, "ab", ua.TypeIDByteString, []byte("ab")},
		{"double array", 11, []any{1.5, 2.5}, ua.TypeIDDouble, []float64{1.5, 2.5}},
		{"int32 array", 6, []any{float64(1), float64(2)}, ua.TypeIDInt32, []int32{1, 2}},
		{"localized text", 21, map[string]any{"text": "hi", "locale": "en"}, ua.TypeIDLocalizedText, &ua.LocalizedText{Locale: "en", Text: "hi"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newSessionReplay([]string{})
			s.readQ.push([]*ua.DataValue{replayValue(ua.NewNumericNodeID(0, tc.dataType))})
			s.writeQ.push(ua.StatusOK)
			body := invokeBody("opcua:ns=1;s=Level", map[string]any{"operation": "write", "value": tc.value})
			_, err := invoke(context.Background(), s, &body.Definition, body)
			require.NoError(t, err)
			require.Len(t, s.writes, 1)
			require.Equal(t, tc.typeID, s.writes[0].Value.Value.Type())
			require.Equal(t, tc.goValue, s.writes[0].Value.Value.Value())
		})
	}
}

func TestInvokeWriteRejectsNonBuiltInDataTypes(t *testing.T) {
	cases := []struct {
		name     string
		dataType *ua.DataValue
		failure  bool
	}{
		{"extension object", replayValue(ua.NewNumericNodeID(0, 22)), true},
		{"null", replayValue(ua.NewNumericNodeID(0, 0)), true},
		{"failed read", replayStatus(ua.StatusBadNodeIDUnknown), false},
		{"value is not a node id", replayValue("Double"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newSessionReplay([]string{})
			s.readQ.push([]*ua.DataValue{tc.dataType})
			body := invokeBody("opcua:ns=1;s=Level", map[string]any{"operation": "write", "value": 1.0})
			_, err := invoke(context.Background(), s, &body.Definition, body)
			require.Error(t, err)
			var failure *Error
			if tc.failure {
				require.ErrorAs(t, err, &failure)
				require.Equal(t, codeProtocolFailed, failure.Code)
			} else {
				// The Node adapter threw from getBuiltInDataType; the outcome
				// stays unknown instead of a protocol failure.
				require.NotErrorAs(t, err, &failure)
			}
			require.Empty(t, s.writes)
		})
	}
}

func TestInvokeWriteRejectsMismatchedValues(t *testing.T) {
	cases := []struct {
		name     string
		dataType uint32
		value    any
	}{
		{"string for a double", 11, "abc"},
		{"boolean for a double", 11, true},
		{"number for a boolean", 1, float64(1)},
		{"number for a string", 12, float64(5)},
		{"out of range int32", 6, 2147483648.0},
		{"64-bit integer array", 8, []any{float64(1)}},
		{"string for a byte string", 15, float64(5)},
		{"date time string", 13, "2026-01-01T00:00:00Z"},
		{"object for a string", 12, map[string]any{"text": "hi"}},
		{"nested array", 11, []any{[]any{1.5}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newSessionReplay([]string{})
			s.readQ.push([]*ua.DataValue{replayValue(ua.NewNumericNodeID(0, tc.dataType))})
			body := invokeBody("opcua:ns=1;s=Level", map[string]any{"operation": "write", "value": tc.value})
			_, err := invoke(context.Background(), s, &body.Definition, body)
			require.Error(t, err)
			var failure *Error
			require.NotErrorAs(t, err, &failure)
			// The value never reached the device.
			require.Empty(t, s.writes)
		})
	}
}

func TestInvokeWriteReportsBadStatus(t *testing.T) {
	s := newSessionReplay([]string{})
	s.readQ.push([]*ua.DataValue{replayValue(ua.NewNumericNodeID(0, 11))})
	s.writeQ.push(ua.StatusBadDeviceFailure)
	body := invokeBody("opcua:ns=1;s=Level", map[string]any{"operation": "write", "value": -1.0})
	_, err := invoke(context.Background(), s, &body.Definition, body)
	require.Error(t, err)
	var status ua.StatusCode
	require.ErrorAs(t, err, &status)
	require.Equal(t, "BadDeviceFailure", statusName(status))
}

func TestInvokeCallSuccess(t *testing.T) {
	s := newSessionReplay([]string{})
	objectID := ua.NewStringNodeID(1, "Device")
	s.browseQ.push(goodBrowse(replayReference(objectID, ua.NodeClassObject, "Device")))
	s.callQ.push(&ua.CallMethodResult{
		StatusCode: ua.StatusOK,
		OutputArguments: []*ua.Variant{
			mustVariantValue(float64(0)),
			mustVariantValue("ok"),
		},
	})
	body := invokeBody("opcua:ns=1;s=Reset", map[string]any{"operation": "call"})
	result, err := invoke(context.Background(), s, &body.Definition, body)
	require.NoError(t, err)
	require.Equal(t,
		`{"receipt":"method-returned","deviceExecuted":false,`+
			`"outputArguments":[{"dataType":"Double","arrayType":"Scalar","value":0},`+
			`{"dataType":"String","arrayType":"Scalar","value":"ok"}]}`,
		string(result))
	require.Len(t, s.browses, 1)
	browse := s.browses[0]
	require.True(t, browse.NodeID.Equal(ua.NewStringNodeID(1, "Reset")))
	require.Equal(t, ua.BrowseDirectionInverse, browse.BrowseDirection)
	require.True(t, browse.ReferenceTypeID.Equal(ua.NewNumericNodeID(0, refHasComponent)))
	require.True(t, browse.IncludeSubtypes)
	require.Equal(t, uint32(browseResultMask), browse.ResultMask)
	require.Len(t, s.calls, 1)
	require.True(t, s.calls[0].ObjectID.Equal(objectID))
	require.True(t, s.calls[0].MethodID.Equal(ua.NewStringNodeID(1, "Reset")))
	require.Empty(t, s.calls[0].InputArguments)
}

// mustVariantValue wraps a Go value as a Variant, panicking on a mismatch.
func mustVariantValue(v any) *ua.Variant {
	variant, err := ua.NewVariant(v)
	if err != nil {
		panic(err)
	}
	return variant
}

func TestInvokeCallCarriesDeclaredArguments(t *testing.T) {
	s := newSessionReplay([]string{})
	s.browseQ.push(goodBrowse(replayReference(ua.NewStringNodeID(1, "Device"), ua.NodeClassObject, "Device")))
	s.callQ.push(&ua.CallMethodResult{StatusCode: ua.StatusOK})
	body := invokeBody("opcua:ns=1;s=Reset", map[string]any{"operation": "call", "arguments": []any{
		map[string]any{"dataType": "Int32", "value": float64(3)},
		map[string]any{"dataType": "Float", "value": 1.5},
		map[string]any{"dataType": float64(12), "value": "s"},
		map[string]any{"dataType": "LocalizedText", "value": map[string]any{"text": "hi"}},
	}})
	_, err := invoke(context.Background(), s, &body.Definition, body)
	require.NoError(t, err)
	require.Len(t, s.calls, 1)
	inputs := s.calls[0].InputArguments
	require.Len(t, inputs, 4)
	require.Equal(t, ua.TypeIDInt32, inputs[0].Type())
	require.Equal(t, int32(3), inputs[0].Value())
	require.Equal(t, ua.TypeIDFloat, inputs[1].Type())
	require.Equal(t, float32(1.5), inputs[1].Value())
	require.Equal(t, ua.TypeIDString, inputs[2].Type())
	require.Equal(t, "s", inputs[2].Value())
	require.Equal(t, ua.TypeIDLocalizedText, inputs[3].Type())
	require.Equal(t, "hi", inputs[3].Value().(*ua.LocalizedText).Text)
}

func TestInvokeCallOwnerChecks(t *testing.T) {
	cases := []struct {
		name    string
		browse  *ua.BrowseResult
		failure bool
	}{
		{"no owner", goodBrowse(), true},
		{"two owners", goodBrowse(
			replayReference(ua.NewStringNodeID(1, "A"), ua.NodeClassObject, "A"),
			replayReference(ua.NewStringNodeID(1, "B"), ua.NodeClassObject, "B"),
		), true},
		{"owner is not an object", goodBrowse(replayReference(ua.NewStringNodeID(1, "V"), ua.NodeClassVariable, "V")), true},
		{"browse failed", &ua.BrowseResult{StatusCode: ua.StatusBadOutOfMemory}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newSessionReplay([]string{})
			s.browseQ.push(tc.browse)
			body := invokeBody("opcua:ns=1;s=Reset", map[string]any{"operation": "call"})
			_, err := invoke(context.Background(), s, &body.Definition, body)
			require.Error(t, err)
			var failure *Error
			require.ErrorAs(t, err, &failure)
			require.Equal(t, codeProtocolFailed, failure.Code)
			require.Empty(t, s.calls)
		})
	}
}

func TestInvokeCallArgumentChecks(t *testing.T) {
	argument := func(dataType any, value any) map[string]any {
		return map[string]any{"dataType": dataType, "value": value}
	}
	validArguments := func(count int) []any {
		arguments := make([]any, count)
		for i := range arguments {
			arguments[i] = argument("Int32", float64(1))
		}
		return arguments
	}
	cases := []struct {
		name      string
		arguments []any
		failure   bool
	}{
		{"too many arguments", make([]any, 65), true},
		{"data type zero", []any{argument(float64(0), nil)}, true},
		{"data type out of range", []any{argument(float64(22), nil)}, true},
		{"fractional data type", []any{argument(11.5, nil)}, true},
		{"unknown data type name", []any{argument("Phantom", nil)}, true},
		{"argument without a data type", []any{map[string]any{"value": 1.0}}, true},
		{"argument that is not an object", []any{"Int32"}, true},
		{"exactly 64 arguments", validArguments(64), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newSessionReplay([]string{})
			s.browseQ.push(goodBrowse(replayReference(ua.NewStringNodeID(1, "Device"), ua.NodeClassObject, "Device")))
			s.callQ.push(&ua.CallMethodResult{StatusCode: ua.StatusOK})
			body := invokeBody("opcua:ns=1;s=Reset", map[string]any{"operation": "call", "arguments": tc.arguments})
			_, err := invoke(context.Background(), s, &body.Definition, body)
			if tc.failure {
				require.Error(t, err)
				var failure *Error
				require.ErrorAs(t, err, &failure)
				require.Equal(t, codeProtocolFailed, failure.Code)
				require.Empty(t, s.calls)
				return
			}
			require.NoError(t, err)
			require.Len(t, s.calls, 1)
			require.Len(t, s.calls[0].InputArguments, 64)
		})
	}
	t.Run("a null argument crashes the Node adapter and fails unwrapped here", func(t *testing.T) {
		s := newSessionReplay([]string{})
		s.browseQ.push(goodBrowse(replayReference(ua.NewStringNodeID(1, "Device"), ua.NodeClassObject, "Device")))
		body := invokeBody("opcua:ns=1;s=Reset", map[string]any{"operation": "call", "arguments": []any{nil}})
		_, err := invoke(context.Background(), s, &body.Definition, body)
		require.Error(t, err)
		var failure *Error
		require.NotErrorAs(t, err, &failure)
	})
}

func TestInvokeUnknownOperation(t *testing.T) {
	cases := []struct {
		name  string
		input map[string]any
	}{
		{"empty input", map[string]any{}},
		{"other operation", map[string]any{"operation": "reset"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newSessionReplay([]string{})
			body := invokeBody("opcua:ns=1;s=Level", tc.input)
			_, err := invoke(context.Background(), s, &body.Definition, body)
			require.Error(t, err)
			var failure *Error
			require.ErrorAs(t, err, &failure)
			require.Equal(t, codeProtocolFailed, failure.Code)
		})
	}
	t.Run("a non-object input behaves like a missing operation", func(t *testing.T) {
		s := newSessionReplay([]string{})
		body := invokeBody("opcua:ns=1;s=Level", nil)
		body.Input = "junk"
		_, err := invoke(context.Background(), s, &body.Definition, body)
		require.Error(t, err)
		var failure *Error
		require.ErrorAs(t, err, &failure)
		require.Equal(t, codeProtocolFailed, failure.Code)
	})
}

func TestInvokeResourceScope(t *testing.T) {
	s := newSessionReplay([]string{})
	body := invokeBody("opcua:ns=1;s=Other", map[string]any{"operation": "read"})
	_, err := invoke(context.Background(), s, &body.Definition, body)
	require.Error(t, err)
	var failure *Error
	require.ErrorAs(t, err, &failure)
	require.Equal(t, codeResourceScope, failure.Code)
}
