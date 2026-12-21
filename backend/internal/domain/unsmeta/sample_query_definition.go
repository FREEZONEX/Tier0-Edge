package unsmeta

import (
	"context"
	"encoding/json"
	"strings"

	"backend/internal/repo"
	"gorm.io/gorm"
)

// ReadSampleQueryDefinition keeps the Record schema exact and exposes Sample
// field types for query planning. Its Sample projection is not a write schema.
func ReadSampleQueryDefinition(ctx context.Context, id string) (Document, error) {
	_, doc, err := loadReadCollection(ctx, ctx, id, decodeSampleQueryDefinition)
	return doc, err
}

func decodeSampleQueryDefinition(row repo.UnsMeta) (Document, error) {
	doc, err := decode(row)
	if err == nil {
		return doc, nil
	}
	return decodeStoredNullableSample(row, err)
}

// A Record-only write may use the exact Record schema of a collection with a
// nullable Sample field. Never hand the lossy Sample projection to a writer:
// per-Record Sample schemas, Sample ingestion and metadata edits remain strict.
func writableRecordDocument(ctx context.Context, tx *gorm.DB, id string) (Document, error) {
	row, doc, err := writableCollection(ctx, tx, id)
	if err == nil {
		return doc, nil
	}
	doc, err = decodeStoredNullableSample(row, err)
	if err != nil {
		return Document{}, err
	}
	if row.MountID != nil {
		return Document{}, repo.ErrMountedReadOnly
	}
	if doc.SampleSchemaMode != "" {
		return Document{}, ErrSchema
	}
	doc.SampleSchema = nil
	return doc, nil
}

func decodeStoredNullableSample(row repo.UnsMeta, err error) (Document, error) {
	mismatch, ok := err.(*json.UnmarshalTypeError)
	if !ok || mismatch.Value != "array" || !strings.HasPrefix(mismatch.Field, "sampleSchema.") || !strings.HasSuffix(mismatch.Field, ".type") {
		return Document{}, err
	}
	if len(row.Data) > maxMetadataInputBytes {
		return Document{}, ErrSchema
	}
	// Decode all other fields normally: a compatible sample field must not
	// mask a malformed Record schema or discard the Collection's purge state.
	var stored struct {
		Document
		SampleSchema map[string]any `json:"sampleSchema"`
	}
	if err := decodeNumbers(row.Data, &stored); err != nil {
		return Document{}, err
	}
	if !projectSampleQueryTypes(stored.SampleSchema, 0) || Parse(stored.SampleSchema, &stored.Document.SampleSchema) != nil {
		return Document{}, ErrSchema
	}
	if err := stored.Document.Validate("collection"); err != nil {
		return Document{}, err
	}
	return stored.Document, nil
}

// Only a single scalar plus JSON null has an unambiguous scalar query type.
// Visit schema nodes, not sample data, enum literals, or other metadata.
func projectSampleQueryTypes(node map[string]any, depth int) bool {
	if depth > maxSchemaDepth {
		return false
	}
	if pair, ok := node["type"].([]any); ok {
		if depth == 0 || len(pair) != 2 {
			return false
		}
		scalar, nullable := pair[0], pair[1]
		if scalar == "null" {
			scalar, nullable = nullable, scalar
		}
		if nullable != "null" {
			return false
		}
		switch scalar {
		case "integer", "number", "string", "boolean":
			node["type"] = scalar
		default:
			return false
		}
	}
	properties, _ := node["properties"].(map[string]any)
	for _, value := range properties {
		child, ok := value.(map[string]any)
		if !ok || !projectSampleQueryTypes(child, depth+1) {
			return false
		}
	}
	if items, ok := node["items"].(map[string]any); ok {
		return projectSampleQueryTypes(items, depth+1)
	}
	return true
}
