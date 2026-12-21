package streamexec

import (
	"encoding/json"
	"errors"

	"github.com/dop251/goja"
)

// OPC 10000-14 JSON NetworkMessage/DataSetMessage layout, as used by open62541.
// https://reference.opcfoundation.org/specs/OPC-10000-14/7.2.5
// https://github.com/open62541/open62541/blob/master/src/pubsub/ua_pubsub_networkmessage_json.c
// This deliberately preserves UA values/statuses and delta frames; it is not a
// UADP decoder, metadata cache, or a stateful DataSetReader.
func decodePubSubJSON(raw json.RawMessage) (json.RawMessage, error) {
	invalid := errors.New("invalid OPC UA PubSub JSON DataSetMessage envelope")
	if len(raw) > MaxJSONBytes {
		return nil, invalid
	}
	var network map[string]json.RawMessage
	if json.Unmarshal(raw, &network) != nil || network == nil {
		return nil, invalid
	}
	// MQTT packet-envelope mode wraps the original application payload.
	if network["MessageType"] == nil && network["payload"] != nil {
		raw = network["payload"]
		var text string
		if json.Unmarshal(raw, &text) == nil {
			raw = json.RawMessage(text)
		}
		network = nil
		if json.Unmarshal(raw, &network) != nil {
			return nil, invalid
		}
	}
	var messageType, messageID string
	if json.Unmarshal(network["MessageType"], &messageType) != nil || json.Unmarshal(network["MessageId"], &messageID) != nil || messageID == "" {
		return nil, invalid
	}
	if messageType == "ua-metadata" {
		return json.RawMessage(`[]`), nil
	}
	if messageType != "ua-data" {
		return nil, invalid
	}
	var messages []json.RawMessage
	if json.Unmarshal(network["Messages"], &messages) != nil {
		var single map[string]json.RawMessage
		if json.Unmarshal(network["Messages"], &single) != nil || single == nil {
			return nil, invalid
		}
		messages = []json.RawMessage{network["Messages"]}
	}
	if len(messages) == 0 {
		return nil, invalid
	}
	result := make([]json.RawMessage, 0, len(messages))
	outputBytes := 2
	for _, rawMessage := range messages {
		var message map[string]json.RawMessage
		if json.Unmarshal(rawMessage, &message) != nil || message == nil {
			return nil, invalid
		}
		var writer uint16
		if message["DataSetWriterId"] == nil || string(message["DataSetWriterId"]) == "null" || json.Unmarshal(message["DataSetWriterId"], &writer) != nil {
			return nil, invalid
		}
		var payload map[string]json.RawMessage
		if json.Unmarshal(message["Payload"], &payload) != nil || payload == nil {
			return nil, invalid
		}
		frame := map[string]json.RawMessage{"message": rawMessage, "messageId": network["MessageId"]}
		for _, pair := range [][2]string{{"PublisherId", "publisherId"}, {"WriterGroupName", "writerGroupName"}, {"DataSetClassId", "dataSetClassId"}} {
			if value := network[pair[0]]; value != nil {
				frame[pair[1]] = value
			}
		}
		encoded, err := json.Marshal(frame)
		if err != nil || len(encoded)+1 > MaxJSONBytes-outputBytes {
			return nil, invalid
		}
		outputBytes += len(encoded) + 1
		result = append(result, encoded)
	}
	return json.Marshal(result)
}

func (p *programVM) pubSubModule() *goja.Object {
	module := p.vm.NewObject()
	_ = module.Set("decodePubSubJSON", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) != 1 {
			p.fail("PubSub decode requires one JSON message")
		}
		raw, err := p.encodeData(call.Argument(0), MaxJSONBytes)
		if text, ok := call.Argument(0).Export().(string); ok {
			raw = json.RawMessage(text)
		}
		if err != nil {
			p.fail("invalid PubSub JSON")
		}
		decoded, err := decodePubSubJSON(raw)
		if err != nil {
			p.fail(err.Error())
		}
		value, err := p.decode(decoded)
		if err != nil {
			p.fail("invalid PubSub JSON")
		}
		return value
	})
	freeze, _ := goja.AssertFunction(p.vm.Get("Object").ToObject(p.vm).Get("freeze"))
	_, _ = freeze(goja.Undefined(), module)
	return module
}
