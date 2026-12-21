package readprofiles

import "strings"

// Example uses the same input envelope as Source.invoke. Tenant-specific required
// fields are defined by the upstream service and can be filled in by the caller.
func (m Mutation) Example() map[string]any {
	data := any(map[string]any{})
	params := map[string]string{}
	if strings.Contains(m.Path, "{id}") || m.Encoding == "emaint" && m.ID == "update-work-order" {
		params["id"] = "123"
	}
	switch m.Encoding {
	case "empty":
		return map[string]any{"params": params}
	case "object":
		params["key"] = "sample.bin"
		data = "AAEC"
	case "asset-xml":
		params["type"] = "File"
		data = `<File assetId="123"/>`
	case "influx":
		data = map[string]any{"points": []any{map[string]any{"fields": map[string]any{"value": 12.5}, "timestamp": "2026-01-01T00:00:00Z"}}}
	case "sql":
		data = map[string]any{"reading": 12.5}
	case "bigquery":
		data = map[string]any{"rows": []any{map[string]any{"insertId": "sample-1", "json": map[string]any{"reading": 12.5}}}}
	case "i3x":
		data = map[string]any{"value": 12.5, "quality": "Good", "timestamp": "2026-01-01T00:00:00Z"}
	case "sitewise":
		data = map[string]any{"entryId": "sample-1", "propertyValues": []any{map[string]any{"value": map[string]any{"doubleValue": 12.5}, "timestamp": map[string]any{"timeInSeconds": 1767225600}}}}
	case "monday":
		data = map[string]any{"board": "123", "name": "Sample"}
	case "monday-update":
		data = map[string]any{"board": "123", "item": "456", "values": `{"text":"Sample"}`}
	case "duro-create":
		data = map[string]any{"inputs": []any{map[string]string{"name": "Sample", "categoryId": "category-id"}}}
	case "duro-update":
		data = map[string]any{"inputs": []any{map[string]any{"id": "component-id", "expectedVersion": 1, "name": "Sample"}}}
	case "sf-person", "sf-employment":
		data = map[string]any{"personIdExternal": "sample"}
	case "emaint":
		data = map[string]any{"brief_desc": "Sample"}
	case "rapid":
		data = map[string]string{"value": "1"}
	case "form":
		data = map[string]string{"name__v": "Sample"}
	case "query":
		data = map[string]string{"name": "Sample"}
	case "sheets":
		data = map[string]any{"values": [][]string{{"Sample"}}}
	}
	out := map[string]any{"data": data}
	if len(params) > 0 {
		out["params"] = params
	}
	if m.Encoding == "if-match" {
		out["headers"] = map[string]string{"If-Match": "W/\"version\""}
	}
	return out
}
func (m Mutation) InputSchema() map[string]any {
	sample := m.Example()
	properties := map[string]any{"data": map[string]any{"examples": []any{sample["data"]}}, "timeoutMs": map[string]any{"type": "integer"}, "headers": map[string]any{"type": "object", "properties": map[string]any{"If-Match": map[string]string{"type": "string"}, "If-None-Match": map[string]string{"type": "string"}}, "additionalProperties": false}}
	required := []string{"data"}
	if m.Encoding == "empty" {
		delete(properties, "data")
		required = []string{}
	}
	if p, ok := sample["params"].(map[string]string); ok {
		keys := sortedKeys(p)
		props := map[string]any{}
		for _, k := range keys {
			props[k] = map[string]any{"type": "string", "examples": []any{p[k]}}
		}
		if m.Encoding == "asset-xml" {
			props["device"] = map[string]string{"type": "string"}
		}
		properties["params"] = map[string]any{"type": "object", "properties": props, "required": keys, "additionalProperties": false}
		required = append(required, "params")
	}
	if m.Encoding == "if-match" {
		required = append(required, "headers")
	}
	return map[string]any{"type": "object", "properties": properties, "required": required, "additionalProperties": false}
}
