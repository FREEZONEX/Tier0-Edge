package unsmeta

import (
	"encoding/json"
	"strings"

	"backend/internal/repo"
	"gorm.io/gorm"
)

// RecordSampleSchemaMode enables per-Record Sample definitions on a Table.
const RecordSampleSchemaMode = "record"

// EffectiveSampleSchema resolves the sample payload schema using the parent Record.
// A field named sampleSchema in a normal Table remains ordinary business data.
func (doc Document) EffectiveSampleSchema(record map[string]any) (*Schema, error) {
	if doc.SampleSchemaMode != RecordSampleSchemaMode {
		return doc.SampleSchema, nil
	}
	input, ok := record["sampleSchema"]
	if !ok {
		return doc.SampleSchema, nil
	}
	var schema Schema
	if input == nil || Parse(input, &schema) != nil || schema.Type != "object" || schema.Validate() != nil {
		return nil, ErrSchema
	}
	if _, ok := schema.Properties["_id"]; ok {
		return nil, ErrSchema
	}
	if _, ok := schema.Properties["_meta"]; ok {
		return nil, ErrSchema
	}
	return &schema, nil
}

// RecordSampleSchema resolves a stored Record without decoding its other metadata.
func (doc Document) RecordSampleSchema(data json.RawMessage) (*Schema, error) {
	if doc.SampleSchemaMode != RecordSampleSchemaMode {
		return doc.SampleSchema, nil
	}
	var fields map[string]json.RawMessage
	if len(data) > 0 {
		if err := json.Unmarshal(data, &fields); err != nil {
			return nil, err
		}
	}
	if schema, exists := fields["sampleSchema"]; exists {
		return doc.EffectiveSampleSchema(map[string]any{"sampleSchema": schema})
	}
	return doc.SampleSchema, nil
}

// isNonGoodQuality reports whether a sample carries an explicit non-Good quality status
// (for example OPC UA Bad* or Uncertain* status codes). Such observations may record an
// empty payload ({}) without fabricating a numeric value while preserving the point schema.
func isNonGoodQuality(quality string) bool {
	trimmed := strings.TrimSpace(quality)
	if trimmed == "" {
		return false
	}
	return !strings.HasPrefix(strings.ToLower(trimmed), "good")
}

func validateSample(schema *Schema, sample map[string]any) error {
	return validateSampleWithQuality(schema, sample, "")
}

func validateSampleWithQuality(schema *Schema, sample map[string]any, quality string) error {
	if schema == nil || sample == nil {
		return ErrData
	}
	if len(sample) == 0 && isNonGoodQuality(quality) {
		return nil
	}
	if path, reason := schema.Explain(sample); reason != "" {
		return &SchemaMismatchError{Path: path, Reason: reason}
	}
	return nil
}

// The caller holds the parent lock for writes. The complete after-image also
// covers the first Record+Sample arriving together and a partial Record upsert.
func (doc Document) validateRecordSamples(tx *gorm.DB, old repo.UnsRecord, after map[string]any, sample map[string]any, quality string, priorSampleInPreview bool) error {
	schema, err := doc.EffectiveSampleSchema(after)
	if err != nil {
		return err
	}
	if sample != nil {
		if err := validateSampleWithQuality(schema, sample, quality); err != nil {
			return err
		}
	}
	if old.ID == "" {
		return nil
	}
	prior, err := doc.RecordSampleSchema(old.Data)
	if err != nil {
		return err
	}
	return validateSchemaTransition(tx, old, prior, schema, priorSampleInPreview)
}

func validateSchemaTransition(tx *gorm.DB, old repo.UnsRecord, prior, schema *Schema, priorSampleInPreview bool) error {
	if compatibleSchema(prior, schema) {
		return nil
	}
	if priorSampleInPreview {
		return ErrSchemaInUse
	}
	var used bool
	binding := string(mustJSON([]map[string]string{{"kind": "sample", "collectionId": old.CollectionID, "recordId": old.ID}}))
	if err := tx.Raw(`SELECT EXISTS (SELECT 1 FROM uns_sample WHERE collection_id=? AND record_id=?)
		OR EXISTS (SELECT 1 FROM uns_meta WHERE kind='topic' AND deleted_at=0 AND data->'fields' @> ?::jsonb)`, old.CollectionID, old.ID, binding).Scan(&used).Error; err != nil {
		return err
	}
	if used {
		return ErrSchemaInUse
	}
	return nil
}
