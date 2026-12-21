package repo

import (
	"encoding/json"

	"gorm.io/gorm"
)

// ProgramRecordParent carries the stored fields needed to reconstruct a Record
// under its transaction lock. The previous Sample schema is checked even if
// the incoming patch replaces it.
type ProgramRecordParent struct {
	UnsRecord
	Declared json.RawMessage
}

func LoadProgramRecordParents(tx *gorm.DB, ids map[string][]string, overwritten []string) ([]ProgramRecordParent, error) {
	groups, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	// A SQL array built from zero rows is empty. jsonb_array_elements_text
	// requires a JSON array even when patches have no fields in common.
	if overwritten == nil {
		overwritten = []string{}
	}
	fields, err := json.Marshal(overwritten)
	if err != nil {
		return nil, err
	}
	var rows []ProgramRecordParent
	// Lock by the full Record primary key. An ANY(ids) join can scan every
	// Record in the plant and compare it with every requested ID in its table.
	err = tx.Raw(`SELECT r.collection_id, r.id,
		       CASE WHEN ?::jsonb = '[]'::jsonb THEN r.data
		            ELSE r.data - ARRAY(SELECT jsonb_array_elements_text(?::jsonb)) END AS data,
		       r.revision, r.source_id, r.deleted_at, r.data->'sampleSchema' AS declared
		FROM jsonb_each(?::jsonb) AS g
		CROSS JOIN LATERAL jsonb_array_elements_text(g.value) AS point(id)
		CROSS JOIN LATERAL (
			SELECT collection_id, id, data, revision, source_id, deleted_at FROM public.uns_record
			WHERE collection_id = g.key AND id = point.id FOR UPDATE
		) AS r`, string(fields), string(fields), string(groups)).Scan(&rows).Error
	return rows, err
}

// WriteProgramRecords applies validated after-images under the caller's Record
// locks. Unchanged values leave revision, updated_at and the change log intact.
func WriteProgramRecords(tx *gorm.DB, creates, updates []UnsRecord, now int64) error {
	if len(creates) != 0 {
		if err := tx.Select("CollectionID", "ID", "Data", "Revision", "CreatedAt", "UpdatedAt").CreateInBatches(&creates, MaxProgramSourceSampleBatch).Error; err != nil {
			return err
		}
	}
	if len(updates) == 0 {
		return nil
	}
	type update struct {
		CollectionID string          `json:"collection_id"`
		ID           string          `json:"id"`
		Data         json.RawMessage `json:"data"`
	}

	values := make([]update, len(updates))
	for i, row := range updates {
		values[i] = update{row.CollectionID, row.ID, row.Data}
	}
	payload, err := json.Marshal(values)
	if err != nil {
		return err
	}
	return tx.Exec(`UPDATE public.uns_record AS r SET data=v.data, revision=r.revision+1, updated_at=?
		FROM jsonb_to_recordset(?::jsonb) AS v(collection_id text,id text,data jsonb)
		WHERE (r.collection_id,r.id)=(v.collection_id,v.id) AND r.data IS DISTINCT FROM v.data`, now, string(payload)).Error
}
