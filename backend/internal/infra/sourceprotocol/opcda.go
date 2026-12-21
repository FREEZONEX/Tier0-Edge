package sourceprotocol

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"backend/internal/domain/sourcestream"
	"backend/internal/infra/sourceprotocol/opcdaruntime"
)

type opcdaManager interface {
	Read(context.Context, int64, opcdaruntime.Config, []string) ([]opcdaruntime.Reading, error)
	Browse(context.Context, int64, opcdaruntime.Config, string, string) ([]opcdaruntime.BrowseNode, error)
	Write(context.Context, int64, opcdaruntime.Config, []string, []any) ([]opcdaruntime.WriteResult, error)
	Release(int64)
	Close()
}

type opcdaHandler struct {
	manager opcdaManager
}

func NewOPCDAHandler() FieldbusHandler {
	return &opcdaHandler{manager: opcdaruntime.NewManager()}
}

func (h *opcdaHandler) Protocol() sourcestream.Protocol { return sourcestream.OPCDA }
func (h *opcdaHandler) Release(sourceID int64)          { h.manager.Release(sourceID) }
func (h *opcdaHandler) Close()                          { h.manager.Close() }

func opcdaTargetConfig(request wireRequest) (opcdaruntime.Config, error) {
	if request.Credential.Kind != "basic" || request.Credential.Username == "" || request.Credential.Secret == "" {
		return opcdaruntime.Config{}, wireFailure(wireCredentialInvalid, sourcestream.ErrCredential)
	}
	endpoint, err := url.Parse(request.Definition.Endpoint)
	if err != nil || endpoint.Hostname() == "" {
		return opcdaruntime.Config{}, wireFailure(wireProtocolFailed, errors.New("opcda: invalid endpoint"))
	}
	return opcdaruntime.Config{
		Host: endpoint.Hostname(), Username: request.Credential.Username, Password: request.Credential.Secret,
		Timeout: request.Definition.FieldbusTimeout(5 * time.Second),
	}, nil
}

func opcdaConfig(request wireRequest) (opcdaruntime.Config, error) {
	if err := request.Definition.Validate(); err != nil {
		return opcdaruntime.Config{}, wireFailure(wireProtocolFailed, err)
	}
	if request.Definition.OPCDA == nil {
		return opcdaruntime.Config{}, wireFailure(wireProtocolFailed, errors.New("opcda: missing settings"))
	}
	cfg, err := opcdaTargetConfig(request)
	if err != nil {
		return opcdaruntime.Config{}, err
	}
	cfg.CLSID = request.Definition.OPCDA.CLSID
	return cfg, nil
}

func (h *opcdaHandler) Probe(ctx context.Context, request wireRequest) error {
	cfg, err := opcdaConfig(request)
	if err != nil {
		return err
	}
	if len(request.Definition.OPCDA.ItemIDs) == 0 {
		client, err := opcdaruntime.Connect(ctx, cfg)
		if err != nil {
			return wireFailure(wireUnavailable, err)
		}
		defer client.Close(ctx)
		return nil
	}
	itemIDs := request.Definition.OPCDA.ItemIDs
	readings, err := h.manager.Read(ctx, request.SourceID, cfg, itemIDs)
	if err != nil {
		return wireFailure(wireUnavailable, err)
	}
	if len(readings) != len(itemIDs) {
		return wireFailure(wireProtocolFailed, errors.New("opcda: invalid reading count"))
	}
	unreadable := make([]opcdaUnreadable, 0)
	for i, reading := range readings {
		if reading.ItemID != itemIDs[i] {
			return wireFailure(wireProtocolFailed, errors.New("opcda: invalid reading identities"))
		}
		reason := ""
		switch {
		case reading.HRESULT < 0:
			reason = fmt.Sprintf("HRESULT 0x%08X", uint32(reading.HRESULT))
		case reading.Value == nil && reading.Quality != opcdaruntime.QualityGood:
			reason = fmt.Sprintf("no value (quality %s, word %d)", reading.Quality, reading.QualityWord)
		case reading.Value == nil:
			reason = "no value"
		case reading.Quality == opcdaruntime.QualityBad:
			reason = fmt.Sprintf("bad quality (word %d)", reading.QualityWord)
		}
		if reason != "" {
			unreadable = append(unreadable, opcdaUnreadable{ItemID: reading.ItemID, Reason: reason})
		}
	}
	if len(unreadable) == 0 {
		return nil
	}
	message := formatOPCDAUnreadable(unreadable, len(itemIDs)-len(unreadable), len(itemIDs))
	return sourcestream.WithNativeError(
		wireFailure(wireProtocolFailed, sourcestream.ErrSourcePointRejected),
		&sourcestream.NativeErrorDetail{Code: "SOURCE_POINT_READ_FAILED", Message: message},
	)
}

type opcdaUnreadable struct {
	ItemID string
	Reason string
}

func formatOPCDAUnreadable(points []opcdaUnreadable, readable, total int) string {
	prefix := fmt.Sprintf("%d of %d OPC DA points unreadable: ", len(points), total)
	suffix := fmt.Sprintf("; %d readable", readable)
	parts := make([]string, 0, len(points))
	used := len([]rune(prefix)) + len([]rune(suffix))
	remaining := 0
	for i, point := range points {
		id := []rune(point.ItemID)
		if len(id) > 96 {
			id = append(id[:93], []rune("...")...)
		}
		part := fmt.Sprintf("%s (%s)", string(id), point.Reason)
		need := len([]rune(part))
		if len(parts) > 0 {
			need += 2
		}
		if used+need > 500 {
			remaining = len(points) - i
			break
		}
		parts = append(parts, part)
		used += need
	}
	message := prefix + strings.Join(parts, ", ")
	if remaining > 0 {
		message += fmt.Sprintf("... (+%d more)", remaining)
	}
	message += suffix
	runes := []rune(message)
	if len(runes) > 512 {
		message = string(runes[:512])
	}
	return message
}

// OPC DA type metadata is inferred from the server's current reading because
// many OPC DA 1.0/2.0 servers return empty IOPCItemProperties catalogs.
func opcdaValueDataType(value any) string {
	switch value.(type) {
	case bool:
		return "Boolean"
	case string:
		return "String"
	case time.Time:
		return "DateTime"
	case uint8:
		return "UInt8"
	case uint16:
		return "UInt16"
	case uint32:
		return "UInt32"
	case uint, uint64:
		return "UInt64"
	case int, int8, int16, int32, int64:
		return "Integer"
	case float32:
		return "Float"
	case float64:
		return "Double"
	default:
		return ""
	}
}

func (h *opcdaHandler) Servers(ctx context.Context, request wireRequest) ([]opcdaruntime.ServerInfo, error) {
	cfg, err := opcdaTargetConfig(request)
	if err != nil {
		return nil, err
	}
	servers, err := opcdaruntime.ListServers(ctx, cfg)
	if err != nil {
		return nil, wireFailure(wireUnavailable, err)
	}
	return servers, nil
}

func opcdaWritable(options *sourcestream.OPCDAOptions, itemID string) bool {
	return options != nil && slices.Contains(options.ItemIDs, itemID) && slices.Contains(options.WritableItemIDs, itemID)
}

func (h *opcdaHandler) Discover(ctx context.Context, request wireRequest) ([]sourcestream.NativeResource, error) {
	if err := request.Definition.Validate(); err != nil {
		return nil, wireFailure(wireProtocolFailed, err)
	}
	if request.Parent != "" {
		cfg, err := opcdaConfig(request)
		if err != nil {
			return nil, err
		}
		branch := strings.TrimPrefix(request.Parent, "opcda:")
		if branch == "/" || branch == "." {
			branch = ""
		} else {
			branch = strings.TrimPrefix(branch, "/")
		}
		nodes, err := h.manager.Browse(ctx, request.SourceID, cfg, branch, "")
		if err != nil {
			return nil, wireFailure(wireUnavailable, err)
		}
		resources := make([]sourcestream.NativeResource, 0, len(nodes))
		for _, node := range nodes {
			var models []sourcestream.AccessModel
			if node.IsItem {
				models = []sourcestream.AccessModel{sourcestream.Publish, sourcestream.RequestReply}
			}
			resources = append(resources, sourcestream.NativeResource{
				ID: "opcda:" + node.ItemID, Name: node.Name, Models: models,
				Metadata: map[string]any{
					"itemId": node.ItemID, "browsable": node.HasChildren, "isItem": node.IsItem,
					"origin": "browse", "writable": false,
				},
			})
		}
		return resources, nil
	}
	dataTypes := map[string]string{}
	if cfg, cfgErr := opcdaConfig(request); cfgErr == nil {
		if readings, readErr := h.manager.Read(ctx, request.SourceID, cfg, request.Definition.OPCDA.ItemIDs); readErr == nil {
			for _, reading := range readings {
				if reading.HRESULT < 0 {
					continue
				}
				if dataType := opcdaValueDataType(reading.Value); dataType != "" {
					dataTypes[reading.ItemID] = dataType
				}
			}
		}
	}
	resources := make([]sourcestream.NativeResource, 0, len(request.Definition.OPCDA.ItemIDs))
	for _, itemID := range request.Definition.OPCDA.ItemIDs {
		writable := opcdaWritable(request.Definition.OPCDA, itemID)
		models := []sourcestream.AccessModel{sourcestream.Publish, sourcestream.RequestReply}
		if writable {
			models = append(models, sourcestream.Subscribe)
		}
		metadata := map[string]any{"itemId": itemID, "writable": writable, "readOnly": !writable, "origin": "configured"}
		if dataType := dataTypes[itemID]; dataType != "" {
			metadata["dataType"] = dataType
		}
		resources = append(resources, sourcestream.NativeResource{
			ID: "opcda:" + itemID, Name: itemID, Models: models, Metadata: metadata,
		})
	}
	return resources, nil
}

func (h *opcdaHandler) Invoke(ctx context.Context, request wireRequest, reference string, input any) (any, error) {
	if request.Definition.OPCDA == nil {
		return nil, wireFailure(wireProtocolFailed, errors.New("opcda: missing settings"))
	}
	operation := "read"
	var value any
	var valueType string
	if object, ok := input.(map[string]any); ok {
		if declared, ok := object["operation"].(string); ok && declared != "" {
			operation = declared
		}
		if operation == "write" {
			declared, exists := object["value"]
			if !exists {
				return nil, wireFailure(wireProtocolFailed, errors.New("opcda: write requires value"))
			}
			value = declared
			if hint, ok := object["valueType"].(string); ok {
				valueType = hint
			}
		}
	}
	if operation != "read" && operation != "write" {
		return nil, wireFailure(wireProtocolFailed, errors.New("opcda: unsupported operation"))
	}
	itemID, declared := strings.CutPrefix(reference, "opcda:")
	if !declared || !slices.Contains(request.Definition.OPCDA.ItemIDs, itemID) {
		return nil, wireFailure(wireProtocolFailed, errors.New("opcda: undeclared resource"))
	}
	if operation == "write" {
		if !opcdaWritable(request.Definition.OPCDA, itemID) {
			return nil, wireFailure(wireProtocolFailed, fmt.Errorf("opcda: point %q is not writable", itemID))
		}
		if valueType != "" {
			converted, err := coerceOPCDAWriteValue(value, valueType)
			if err != nil {
				return nil, wireFailure(wireProtocolFailed, err)
			}
			value = converted
		}
		cfg, err := opcdaConfig(request)
		if err != nil {
			return nil, err
		}
		results, err := h.manager.Write(ctx, request.SourceID, cfg, []string{itemID}, []any{value})
		if err != nil {
			return nil, wireFailure(wireUnavailable, err)
		}
		if len(results) != 1 {
			return nil, wireFailure(wireProtocolFailed, errors.New("opcda: invalid write result count"))
		}
		if results[0].HRESULT < 0 {
			return nil, wireFailure(wireProtocolFailed, fmt.Errorf("opcda: write rejected for %q with HRESULT 0x%08X", itemID, uint32(results[0].HRESULT)))
		}
		return map[string]any{
			"receipt": "operation-accepted", "operation": "write", "itemId": itemID,
			"hresult": results[0].HRESULT, "statusCode": "Good",
		}, nil
	}
	values, err := h.poll(ctx, request, []sourcestream.NativeResource{{ID: reference, Name: itemID}})
	if err != nil {
		return nil, err
	}
	return values[reference], nil
}

func coerceOPCDAWriteValue(value any, hint string) (any, error) {
	switch strings.ToLower(strings.TrimSpace(hint)) {
	case "", "auto":
		return value, nil
	case "bool", "boolean":
		v, ok := value.(bool)
		if !ok {
			return nil, errors.New("opcda: write value is not a boolean")
		}
		return v, nil
	case "string", "bstr":
		v, ok := value.(string)
		if !ok {
			return nil, errors.New("opcda: write value is not a string")
		}
		return v, nil
	case "i2", "int16":
		v, ok := numberAsFloat(value)
		if !ok || v != float64(int16(v)) {
			return nil, errors.New("opcda: write value is not an int16")
		}
		return int16(v), nil
	case "i4", "int32", "int":
		v, ok := numberAsFloat(value)
		if !ok || v != float64(int32(v)) {
			return nil, errors.New("opcda: write value is not an int32")
		}
		return int32(v), nil
	case "ui1", "uint8", "byte":
		v, ok := numberAsFloat(value)
		if !ok || v < 0 || v > 255 || v != float64(uint8(v)) {
			return nil, errors.New("opcda: write value is not a uint8")
		}
		return uint8(v), nil
	case "ui2", "uint16", "ushort", "word":
		v, ok := numberAsFloat(value)
		if !ok || v < 0 || v > 65535 || v != float64(uint16(v)) {
			return nil, errors.New("opcda: write value is not a uint16")
		}
		return uint16(v), nil
	case "ui4", "uint32", "uint", "dword":
		v, ok := numberAsFloat(value)
		if !ok || v < 0 || v > 4294967295 || v != float64(uint32(v)) {
			return nil, errors.New("opcda: write value is not a uint32")
		}
		return uint32(v), nil
	case "ui8", "uint64":
		v, ok := numberAsFloat(value)
		if !ok || v < 0 || v > 9007199254740991 || v != float64(uint64(v)) {
			return nil, errors.New("opcda: write value is not a safe uint64")
		}
		return uint64(v), nil
	case "r4", "float32":
		v, ok := numberAsFloat(value)
		if !ok {
			return nil, errors.New("opcda: write value is not a number")
		}
		return float32(v), nil
	case "r8", "float64", "double":
		v, ok := numberAsFloat(value)
		if !ok {
			return nil, errors.New("opcda: write value is not a number")
		}
		return opcdaruntime.R8Value(v), nil
	default:
		return nil, fmt.Errorf("opcda: unsupported valueType %q", hint)
	}
}

func numberAsFloat(value any) (float64, bool) {
	switch v := value.(type) {
	case float64:
		return v, true
	case float32:
		return float64(v), true
	case int:
		return float64(v), true
	case int8:
		return float64(v), true
	case int16:
		return float64(v), true
	case int32:
		return float64(v), true
	case int64:
		return float64(v), true
	case uint:
		return float64(v), true
	case uint8:
		return float64(v), true
	case uint16:
		return float64(v), true
	case uint32:
		return float64(v), true
	case uint64:
		return float64(v), true
	default:
		return 0, false
	}
}

func (h *opcdaHandler) poll(ctx context.Context, request wireRequest, resources []sourcestream.NativeResource) (map[string]any, error) {
	cfg, err := opcdaConfig(request)
	if err != nil {
		return nil, err
	}
	allowed := make(map[string]bool, len(request.Definition.OPCDA.ItemIDs))
	for _, item := range request.Definition.OPCDA.ItemIDs {
		allowed[item] = true
	}
	itemIDs := make([]string, len(resources))
	for i, resource := range resources {
		itemIDs[i] = strings.TrimPrefix(resource.ID, "opcda:")
		if !strings.HasPrefix(resource.ID, "opcda:") || !allowed[itemIDs[i]] {
			return nil, wireFailure(wireProtocolFailed, errors.New("opcda: undeclared resource"))
		}
	}
	readings, err := h.manager.Read(ctx, request.SourceID, cfg, itemIDs)
	if err != nil {
		return nil, wireFailure(wireUnavailable, err)
	}
	if len(readings) != len(resources) {
		return nil, wireFailure(wireProtocolFailed, errors.New("opcda: invalid reading count"))
	}
	values := make(map[string]any, len(readings))
	for i, reading := range readings {
		if reading.ItemID != itemIDs[i] {
			return nil, wireFailure(wireProtocolFailed, errors.New("opcda: invalid reading order"))
		}
		value := map[string]any{
			"itemId": reading.ItemID, "value": reading.Value, "qualityWord": reading.QualityWord,
			"statusCode": fmt.Sprintf("%s", reading.Quality), "good": reading.Quality == opcdaruntime.QualityGood,
			"hresult": reading.HRESULT,
		}
		if !reading.SourceTimestamp.IsZero() {
			value["sourceTimestamp"] = reading.SourceTimestamp.UTC().Format(time.RFC3339Nano)
			value["sampleTime"] = reading.SourceTimestamp.UnixMilli()
		}
		values[resources[i].ID] = value
	}
	return values, nil
}
