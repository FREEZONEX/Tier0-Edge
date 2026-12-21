package unsv2

import (
	"context"
	"encoding/json"

	"backend/internal/domain/unsmeta"
	"backend/internal/repo"
)

// Only fields with a compatible type across the selected points can take part in typed
// expressions. Raw Sample reads and _meta queries also work across heterogeneous points.
func querySampleSchema(ctx context.Context, doc unsmeta.Document, collection string, ids []string) (*unsmeta.Schema, error) {
	if doc.SampleSchemaMode != unsmeta.RecordSampleSchemaMode {
		return doc.SampleSchema, nil
	}
	untyped := &unsmeta.Schema{Type: "object"}
	if len(ids) == 0 {
		return untyped, nil
	}
	// A series request can cover more Records than PostgreSQL allows bind parameters.
	rawIDs, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	rows, err := repo.GetUnsConn(ctx).WithContext(ctx).Unscoped().Model(&repo.UnsRecord{}).
		Select("DISTINCT data->'sampleSchema'").Where("collection_id=? AND id = ANY(ARRAY(SELECT jsonb_array_elements_text(?::jsonb)))", collection, string(rawIDs)).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var common *unsmeta.Schema
	for rows.Next() {
		var definition []byte
		if err := rows.Scan(&definition); err != nil {
			return nil, err
		}
		schema := doc.SampleSchema
		if len(definition) > 0 {
			schema, err = doc.EffectiveSampleSchema(map[string]any{"sampleSchema": json.RawMessage(definition)})
			if err != nil {
				return nil, err
			}
		}
		if common == nil {
			common = schema
		} else {
			common = commonSampleQueryFields(common, schema)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if common == nil {
		return untyped, nil
	}
	return common, nil
}

func commonSampleQueryFields(left, right *unsmeta.Schema) *unsmeta.Schema {
	if relationalNumeric(left.Type) && relationalNumeric(right.Type) && left.Type != right.Type {
		return &unsmeta.Schema{Type: "number"}
	}
	if left.Type != right.Type {
		return nil
	}
	out := &unsmeta.Schema{Type: left.Type}
	if left.Format == right.Format {
		out.Format = left.Format
	}
	switch left.Type {
	case "object":
		out.Properties = map[string]unsmeta.Schema{}
		for name, field := range left.Properties {
			if other, exists := right.Properties[name]; exists {
				if child := commonSampleQueryFields(&field, &other); child != nil {
					out.Properties[name] = *child
				}
			}
		}
		// A partial object must stay open for field policies inspecting the whole object.
		if len(out.Properties) == len(left.Properties) && len(out.Properties) == len(right.Properties) &&
			left.AdditionalProperties != nil && !*left.AdditionalProperties && right.AdditionalProperties != nil && !*right.AdditionalProperties {
			out.AdditionalProperties = pipelineClosedObject()
		}
	case "array":
		out.Items = commonSampleQueryFields(left.Items, right.Items)
		if out.Items == nil {
			return nil
		}
	}
	return out
}
