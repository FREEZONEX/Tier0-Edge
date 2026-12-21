package unsv2

import (
	"context"
	"encoding/json"
	"strings"

	"backend/internal/contextx"
	docquery "backend/internal/domain/document/query"
	"backend/internal/domain/unsmeta"
	"backend/internal/repo"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type recordUpdateManyAtomicRequest struct {
	CollectionID   string          `json:"collectionId"`
	Filter         json.RawMessage `json:"filter"`
	Update         json.RawMessage `json:"update"`
	ArrayFilters   []any           `json:"arrayFilters,omitempty"`
	IdempotencyKey string          `json:"idempotencyKey,omitempty"`
	DryRun         bool            `json:"dryRun"`
}

func (s *Service) recordUpdateManyAtomic(ctx context.Context, raw []byte) (any, error) {
	var r recordUpdateManyAtomicRequest
	if err := Decode(raw, &r); err != nil {
		return nil, err
	}
	var value any
	if err := decodeNumberJSON(r.Update, &value); err != nil {
		return nil, invalid("update", "object required")
	}
	update, err := docquery.ParseUpdate(value, r.ArrayFilters)
	if err != nil {
		return nil, invalid("update", err.Error())
	}
	var filter docquery.Node
	// Only the legacy positional $ needs an in-memory predicate. Ordinary
	// updates use the SQL selector, including its full public filter grammar.
	for _, rawFields := range value.(map[string]any) {
		fields, _ := rawFields.(map[string]any)
		for path := range fields {
			if strings.Contains(path, ".$.") || strings.HasSuffix(path, ".$") {
				filter, err = docquery.ParseFilterJSON(r.Filter)
				if err != nil {
					return nil, invalid("filter", err.Error())
				}
			}
		}
	}
	canonical, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	return s.dataMutation(ctx, "recordUpdateManyAtomic", r.CollectionID, "write", r.IdempotencyKey, canonical, r.DryRun, func(bound context.Context, tx *gorm.DB) (map[string]any, error) {
		definition, err := definition(bound, r.CollectionID)
		if err != nil {
			return nil, err
		}
		if definition.RecordSchema == nil {
			return nil, invalid("collectionId", "Collection has no Record schema")
		}
		if actor, ok := contextx.SubjectFrom(bound); ok && actor.MCPRestricted {
			if err := checkMCPDataSchema(definition.RecordSchema, 0); err != nil {
				return nil, err
			}
		}
		predicate, args, err := CompileDataFilter(bound, "records", r.CollectionID, "base:r", r.Filter)
		if err != nil {
			return nil, err
		}
		var now int64
		if err := tx.Raw("SELECT (extract(epoch from transaction_timestamp())*1000)::bigint").Scan(&now).Error; err != nil {
			return nil, err
		}
		var rows []repo.UnsRecord
		query := tx.Table("public.uns_record AS r").Where("r.collection_id=? AND r.deleted_at IS NULL", r.CollectionID).Where(predicate, args...).Order("r.id")
		if err := query.Select("r.id").Find(&rows).Error; err != nil {
			return nil, err
		}
		locks := make([]repo.UnsRecordLock, 0, len(rows))
		for _, row := range rows {
			locks = append(locks, repo.UnsRecordLock{CollectionID: r.CollectionID, RecordID: row.ID})
		}
		if err := repo.LockUnsRecords(tx, locks...); err != nil {
			return nil, err
		}
		rows = nil
		if err := query.Select("r.*").Clauses(clause.Locking{Strength: "UPDATE"}).Find(&rows).Error; err != nil {
			return nil, err
		}
		var modified int64
		for _, row := range rows {
			if err := bound.Err(); err != nil {
				return nil, err
			}
			var before map[string]any
			if err := decodeNumberJSON(row.Data, &before); err != nil {
				return nil, err
			}
			after, err := update.Apply(before, docquery.ApplyContext{NowMs: now, Filter: filter, Arrays: func(path docquery.Path) bool {
				field, ok := unsmeta.SchemaField(definition.RecordSchema, path.Segs)
				return ok && field.Type == "array"
			}})
			if err != nil {
				return nil, invalid("update", err.Error())
			}
			saved, err := s.metadata.SaveRecord(bound, r.CollectionID, row.ID, row.Revision, after)
			if err != nil {
				return nil, classify(err)
			}
			if saved.Revision != row.Revision {
				modified++
			}
		}
		return map[string]any{"matchedCount": len(rows), "modifiedCount": modified, "transactionTime": now, "dryRun": r.DryRun, "replayed": false}, nil
	})
}
