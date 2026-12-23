package unsmeta

import (
	"bytes"
	"context"
	"encoding/json"
	"sort"
	"strings"

	"backend/internal/repo"
	"gorm.io/gorm"
)

const (
	SchemaReplaceMaxRecords    = 10000
	SchemaReplaceMaxBytes      = 16 << 20
	schemaReplaceBatch         = 500
	schemaReplaceMaxViolations = 20
)

// SchemaReplacementError contains rule names and record identities, never data.
type SchemaReplacementError struct {
	Code    string
	Details map[string]any
}

func (e *SchemaReplacementError) Error() string { return e.Code }

type OwnedCollectionSchemaReplacement struct {
	Row            repo.UnsMeta
	Document       Document
	Status         string
	CheckedRecords int
}

type schemaReplacementKey struct{}
type schemaReplacementProof struct {
	connection gorm.ConnPool
	appID, id  string
	revision   int64
	document   []byte
}

func verifiedSchemaReplacement(ctx context.Context, tx *gorm.DB, old repo.UnsMeta, doc Document) bool {
	proof, _ := ctx.Value(schemaReplacementKey{}).(*schemaReplacementProof)
	if proof == nil || tx.Statement == nil || proof.connection != tx.Statement.ConnPool || old.ID != proof.id || old.Revision != proof.revision || old.NativeOwnerApp != proof.appID || old.MountID != nil {
		return false
	}
	raw, err := json.Marshal(doc)
	return err == nil && bytes.Equal(raw, proof.document)
}

// ReplaceOwnedCollectionSchema scans and saves under the same exclusive metadata
// transaction as every ordinary Record writer. Its private proof cannot be
// supplied by API callers or reused on another Collection, revision or SQL tx.
// Authorization of the issued App identity and its current grant is the caller's
// responsibility; ownership and local storage are rechecked here.
func (s *Service) ReplaceOwnedCollectionSchema(ctx context.Context, appID, id string, revision int64, schema *Schema, indexes []IndexSpec, description *string) (OwnedCollectionSchemaReplacement, error) {
	var result OwnedCollectionSchemaReplacement
	if appID == "" || !ValidID(id) || revision <= 0 || schema == nil || schema.Type != "object" {
		return result, ErrInvalid
	}
	if err := schema.Validate(); err != nil {
		return result, err
	}
	schema = NormalizeSchema(schema)
	if _, bad := ClosedSchemaViolation(schema); bad {
		return result, ErrSchema
	}
	if _, bad := SchemaEnumOutOfRange(schema); bad {
		return result, ErrSchema
	}
	err := repo.NewUnsMetaRepo(ctx).Transaction(ctx, func(tx *gorm.DB) error {
		if err := lockMetadata(tx, false); err != nil {
			return err
		}
		txCtx := repo.WithUnsTransaction(ctx, tx)
		row, doc, err := writableCollection(txCtx, tx, id)
		if err != nil {
			return err
		}
		if row.NativeOwnerApp != appID || row.NativeAppTrashRevision != 0 || doc.PurgeJobID != "" {
			return repo.ErrConflict
		}
		if row.Revision != revision {
			return repo.ErrConflict
		}
		if err := repo.RequireLocalCollection(txCtx, id); err != nil {
			return err
		}
		next := doc
		next.RecordSchema, next.Indexes = schema, indexes
		if description != nil {
			next.Description = *description
		}
		next.Retired = MergeRetired(doc.Retired, SchemaRemovals(doc.RecordSchema, schema), schema)
		if err := next.Validate("collection"); err != nil {
			return err
		}
		result = OwnedCollectionSchemaReplacement{Row: row, Document: next, Status: "widened"}
		if SchemaIdentical(doc.RecordSchema, schema) && sameReplacementIndexes(doc.Indexes, indexes) && doc.Description == next.Description {
			result.Status = "unchanged"
			result.Document = doc
			return nil
		}
		if !SchemaWidens(doc.RecordSchema, schema) {
			result.Status = "narrowed"
			result.CheckedRecords, err = checkReplacementRecords(txCtx, tx, id, schema)
			if err != nil {
				return err
			}
		}
		raw, err := json.Marshal(next)
		if err != nil {
			return err
		}
		proof := &schemaReplacementProof{connection: tx.Statement.ConnPool, appID: appID, id: id, revision: revision, document: raw}
		result.Row, err = s.Save(withRevisionAction(context.WithValue(txCtx, schemaReplacementKey{}, proof), "schema_replace"), id, "collection", revision, next)
		return err
	})
	return result, err
}

// SameIndexes compares complete index specs, including TTL options,
// independently of order and shorthand/default spelling.
func SameIndexes(a, b []IndexSpec) bool {
	canonical := func(specs []IndexSpec) string {
		out := make([]string, 0, len(specs))
		for _, spec := range specs {
			ttl := spec.ExpireAfterSeconds
			spec = spec.normalized()
			spec.ExpireAfterSeconds = ttl
			raw, _ := json.Marshal(spec)
			out = append(out, string(raw))
		}
		sort.Strings(out)
		return strings.Join(out, "\n")
	}
	return canonical(a) == canonical(b)
}

func sameReplacementIndexes(a, b []IndexSpec) bool { return SameIndexes(a, b) }

func checkReplacementRecords(ctx context.Context, tx *gorm.DB, id string, schema *Schema) (int, error) {
	var size struct{ Records, Bytes int64 }
	// Cap the aggregate itself as well as the JSON transfer. A collection over
	// the row budget must be migrated explicitly rather than locked for a scan.
	if err := tx.WithContext(ctx).Raw("SELECT count(*) AS records,COALESCE(sum(octet_length(data::text)),0) AS bytes FROM (SELECT data FROM public.uns_record WHERE collection_id=? AND deleted_at IS NULL LIMIT ?) bounded", id, SchemaReplaceMaxRecords+1).Scan(&size).Error; err != nil {
		return 0, err
	}
	if size.Records > SchemaReplaceMaxRecords || size.Bytes > SchemaReplaceMaxBytes {
		return 0, &SchemaReplacementError{Code: "SCHEMA_MIGRATION_TOO_LARGE", Details: map[string]any{"records": size.Records, "bytes": size.Bytes, "maxRecords": SchemaReplaceMaxRecords, "maxBytes": SchemaReplaceMaxBytes}}
	}
	checked, cursor := 0, ""
	violations := []map[string]any{}
	for {
		var rows []repo.UnsRecord
		if err := tx.WithContext(ctx).Select("id,data").Where("collection_id=? AND id>?", id, cursor).Order("id").Limit(schemaReplaceBatch).Find(&rows).Error; err != nil {
			return checked, err
		}
		for _, row := range rows {
			checked++
			cursor = row.ID
			var value any
			if err := decodeNumbers(row.Data, &value); err != nil {
				return checked, err
			}
			if path, reason := schema.Explain(value); reason != "" {
				violations = append(violations, map[string]any{"recordId": row.ID, "path": path, "reason": reason})
				if len(violations) >= schemaReplaceMaxViolations {
					break
				}
			}
		}
		if len(rows) < schemaReplaceBatch || len(violations) >= schemaReplaceMaxViolations {
			break
		}
	}
	if len(violations) > 0 {
		return checked, &SchemaReplacementError{Code: "SCHEMA_DATA_VIOLATION", Details: map[string]any{"violations": violations, "checked": checked}}
	}
	return checked, nil
}
