package unsmeta

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"backend/internal/contextx"
	"backend/internal/domain/common"
	"backend/internal/repo"
	"gorm.io/gorm"
)

type revisionMetaKey struct{}

type revisionContextMeta struct {
	action       string
	changeReason string
}

// WithChangeReason attaches an optional user-provided change reason for the
// revision snapshot recorded by the enclosing metadata mutation.
func WithChangeReason(ctx context.Context, reason string) context.Context {
	meta := revisionMetaFrom(ctx)
	meta.changeReason = strings.TrimSpace(reason)
	return context.WithValue(ctx, revisionMetaKey{}, meta)
}

func withRevisionAction(ctx context.Context, action string) context.Context {
	meta := revisionMetaFrom(ctx)
	meta.action = action
	return context.WithValue(ctx, revisionMetaKey{}, meta)
}

func revisionMetaFrom(ctx context.Context) revisionContextMeta {
	if ctx == nil {
		return revisionContextMeta{}
	}
	meta, _ := ctx.Value(revisionMetaKey{}).(revisionContextMeta)
	return meta
}

type MetadataFieldDiff struct {
	Field  string `json:"field"`
	Before any    `json:"before,omitempty"`
	After  any    `json:"after,omitempty"`
}

type SchemaFieldChange struct {
	Field          string `json:"field"`
	Change         string `json:"change"` // added | removed | modified
	BeforeType     string `json:"beforeType,omitempty"`
	AfterType      string `json:"afterType,omitempty"`
	BeforeRequired *bool  `json:"beforeRequired,omitempty"`
	AfterRequired  *bool  `json:"afterRequired,omitempty"`
	BeforeUnit     string `json:"beforeUnit,omitempty"`
	AfterUnit      string `json:"afterUnit,omitempty"`
	BeforeTitle    string `json:"beforeTitle,omitempty"`
	AfterTitle     string `json:"afterTitle,omitempty"`
}

type IndexChange struct {
	Change string `json:"change"` // added | removed
	Spec   string `json:"spec"`
}

type MetadataDiff struct {
	ChangedFields       []string            `json:"changedFields"`
	FieldChanges        []MetadataFieldDiff `json:"fieldChanges,omitempty"`
	RecordSchemaChanges []SchemaFieldChange `json:"recordSchemaChanges,omitempty"`
	SampleSchemaChanges []SchemaFieldChange `json:"sampleSchemaChanges,omitempty"`
	IndexChanges        []IndexChange       `json:"indexChanges,omitempty"`
	SemanticsChanged    bool                `json:"semanticsChanged,omitempty"`
	FieldsChanged       bool                `json:"fieldsChanged,omitempty"`
	RolledBackFrom      int64               `json:"rolledBackFrom,omitempty"`
	RolledBackTo        int64               `json:"rolledBackTo,omitempty"`
}

type MetadataRevisionItem struct {
	Kind         string          `json:"kind"`
	MetaID       string          `json:"metaId"`
	Revision     int64           `json:"revision"`
	Action       string          `json:"action"`
	DeletedAt    int64           `json:"deletedAt"`
	Document     json.RawMessage `json:"document"`
	Summary      json.RawMessage `json:"summary"`
	OperatorID   string          `json:"operatorId"`
	OperatorName string          `json:"operatorName"`
	ChangeReason string          `json:"changeReason"`
	CreatedAt    int64           `json:"createdAt"`
	Synthesized  bool            `json:"synthesized,omitempty"`
}

type MetadataRevisionPage struct {
	Kind            string                 `json:"kind"`
	ID              string                 `json:"id"`
	CurrentRevision int64                  `json:"currentRevision"`
	DeletedAt       int64                  `json:"deletedAt"`
	Total           int64                  `json:"total"`
	Page            int                    `json:"page"`
	Size            int                    `json:"size"`
	Items           []MetadataRevisionItem `json:"items"`
}

type MetadataRevisionDiff struct {
	Kind         string          `json:"kind"`
	ID           string          `json:"id"`
	FromRevision int64           `json:"fromRevision"`
	ToRevision   int64           `json:"toRevision"`
	FromDocument json.RawMessage `json:"fromDocument"`
	ToDocument   json.RawMessage `json:"toDocument"`
	Diff         MetadataDiff    `json:"diff"`
}

func isTrackedMetaKind(kind string) bool {
	return kind == "directory" || kind == "folder" || kind == "topic" || kind == "collection"
}

func canonicalKind(kind string) string {
	if kind == "folder" {
		return "directory"
	}
	return kind
}

func storageToDomainKind(kind string) string {
	if kind == "directory" {
		return "folder"
	}
	return kind
}

func revisionActor(ctx context.Context) (string, string) {
	subject, ok := contextx.SubjectFrom(ctx)
	if !ok {
		return "system", "system"
	}
	if subject.UserID > 0 {
		id := strconv.FormatInt(subject.UserID, 10)
		name := strings.TrimSpace(subject.UserName)
		if name == "" {
			name = strings.TrimSpace(subject.Email)
		}
		if name == "" {
			name = id
		}
		return id, name
	}
	if subject.APIKeyAppID != "" {
		name := strings.TrimSpace(subject.APIKeyName)
		if name == "" {
			name = subject.APIKeyAppID
		}
		return "app:" + subject.APIKeyAppID, name
	}
	if subject.APIKeyID > 0 {
		id := "apikey:" + strconv.FormatInt(subject.APIKeyID, 10)
		name := strings.TrimSpace(subject.APIKeyName)
		if name == "" {
			name = id
		}
		return id, name
	}
	return "system", "system"
}

func truncateRunes(s string, max int) string {
	runes := []rune(strings.TrimSpace(s))
	if len(runes) <= max {
		return string(runes)
	}
	return string(runes[:max])
}

func appendMetaRevision(ctx context.Context, tx *gorm.DB, old repo.UnsMeta, saved repo.UnsMeta, action string, summary any) error {
	if !isTrackedMetaKind(saved.Kind) || saved.MountID != nil || saved.Revision <= 0 {
		return nil
	}
	revRepo := repo.NewUnsMetaRevisionRepo(tx)
	kind := canonicalKind(saved.Kind)
	if old.ID != "" && old.Revision > 0 && old.Revision != saved.Revision {
		backfillTime := old.UpdatedAt
		if backfillTime <= 0 {
			backfillTime = old.CreatedAt
		}
		if err := revRepo.Append(ctx, repo.UnsMetaRevision{
			Kind:         kind,
			MetaID:       old.ID,
			Revision:     old.Revision,
			Action:       "backfill",
			DeletedAt:    old.DeletedAt,
			Document:     old.Data,
			Summary:      json.RawMessage(`{}`),
			OperatorID:   "system",
			OperatorName: "system",
			CreatedAt:    backfillTime,
		}); err != nil {
			return err
		}
	}
	opID, opName := revisionActor(ctx)
	meta := revisionMetaFrom(ctx)
	if meta.action != "" && action == "update" {
		action = meta.action
	}
	reason := truncateRunes(meta.changeReason, common.DescMaxLen)
	summaryRaw := json.RawMessage(`{}`)
	if summary != nil {
		if encoded, err := json.Marshal(summary); err == nil && len(encoded) > 0 {
			summaryRaw = encoded
		}
	}
	stamp := saved.UpdatedAt
	if stamp <= 0 {
		stamp = time.Now().UnixMilli()
	}
	return revRepo.Append(ctx, repo.UnsMetaRevision{
		Kind:         kind,
		MetaID:       saved.ID,
		Revision:     saved.Revision,
		Action:       action,
		DeletedAt:    saved.DeletedAt,
		Document:     saved.Data,
		Summary:      summaryRaw,
		OperatorID:   opID,
		OperatorName: opName,
		ChangeReason: reason,
		CreatedAt:    stamp,
	})
}

// ComputeMetadataDiff produces a stable, UI-friendly diff between two metadata Documents.
func ComputeMetadataDiff(before, after Document) MetadataDiff {
	diff := MetadataDiff{ChangedFields: []string{}}
	addField := func(name string, oldVal, newVal any) {
		if equalJSONValues(oldVal, newVal) {
			return
		}
		diff.ChangedFields = append(diff.ChangedFields, name)
		diff.FieldChanges = append(diff.FieldChanges, MetadataFieldDiff{
			Field:  name,
			Before: oldVal,
			After:  newVal,
		})
	}
	addField("name", before.Name, after.Name)
	addField("description", before.Description, after.Description)
	addField("parentId", before.ParentID, after.ParentID)
	addField("sampleSchemaMode", before.SampleSchemaMode, after.SampleSchemaMode)
	addField("viewMode", before.ViewMode, after.ViewMode)
	addField("collectionId", before.CollectionID, after.CollectionID)

	if !reflect.DeepEqual(before.RecordSchema, after.RecordSchema) {
		diff.ChangedFields = append(diff.ChangedFields, "recordSchema")
		diff.RecordSchemaChanges = diffObjectSchemas(before.RecordSchema, after.RecordSchema)
	}
	if !reflect.DeepEqual(before.SampleSchema, after.SampleSchema) {
		diff.ChangedFields = append(diff.ChangedFields, "sampleSchema")
		diff.SampleSchemaChanges = diffObjectSchemas(before.SampleSchema, after.SampleSchema)
	}
	if !sameReplacementIndexes(before.Indexes, after.Indexes) {
		diff.ChangedFields = append(diff.ChangedFields, "indexes")
		diff.IndexChanges = diffIndexes(before.Indexes, after.Indexes)
	}
	if !reflect.DeepEqual(before.Semantics, after.Semantics) {
		diff.ChangedFields = append(diff.ChangedFields, "semantics")
		diff.SemanticsChanged = true
	}
	if !reflect.DeepEqual(before.Columns, after.Columns) {
		diff.ChangedFields = append(diff.ChangedFields, "columns")
		diff.FieldsChanged = true
	}
	if !reflect.DeepEqual(before.Fields, after.Fields) {
		diff.ChangedFields = append(diff.ChangedFields, "fields")
		diff.FieldsChanged = true
	}
	return diff
}

func diffObjectSchemas(before, after *Schema) []SchemaFieldChange {
	beforeProps := map[string]Schema{}
	afterProps := map[string]Schema{}
	beforeReq := map[string]bool{}
	afterReq := map[string]bool{}
	if before != nil {
		beforeProps = before.Properties
		for _, k := range before.Required {
			beforeReq[k] = true
		}
	}
	if after != nil {
		afterProps = after.Properties
		for _, k := range after.Required {
			afterReq[k] = true
		}
	}
	keys := map[string]bool{}
	for k := range beforeProps {
		keys[k] = true
	}
	for k := range afterProps {
		keys[k] = true
	}
	sorted := make([]string, 0, len(keys))
	for k := range keys {
		sorted = append(sorted, k)
	}
	sort.Strings(sorted)

	changes := []SchemaFieldChange{}
	for _, k := range sorted {
		bProp, inB := beforeProps[k]
		aProp, inA := afterProps[k]
		bReq := beforeReq[k]
		aReq := afterReq[k]
		switch {
		case !inB && inA:
			req := aReq
			changes = append(changes, SchemaFieldChange{
				Field:         k,
				Change:        "added",
				AfterType:     schemaDisplayType(aProp),
				AfterRequired: &req,
				AfterUnit:     aProp.Unit,
				AfterTitle:    aProp.Title,
			})
		case inB && !inA:
			req := bReq
			changes = append(changes, SchemaFieldChange{
				Field:          k,
				Change:         "removed",
				BeforeType:     schemaDisplayType(bProp),
				BeforeRequired: &req,
				BeforeUnit:     bProp.Unit,
				BeforeTitle:    bProp.Title,
			})
		case !reflect.DeepEqual(bProp, aProp) || bReq != aReq:
			br, ar := bReq, aReq
			changes = append(changes, SchemaFieldChange{
				Field:          k,
				Change:         "modified",
				BeforeType:     schemaDisplayType(bProp),
				AfterType:      schemaDisplayType(aProp),
				BeforeRequired: &br,
				AfterRequired:  &ar,
				BeforeUnit:     bProp.Unit,
				AfterUnit:      aProp.Unit,
				BeforeTitle:    bProp.Title,
				AfterTitle:     aProp.Title,
			})
		}
	}
	return changes
}

func schemaDisplayType(s Schema) string {
	if s.Format != "" {
		return s.Type + " (" + s.Format + ")"
	}
	if s.Type == "array" && s.Items != nil && s.Items.Type != "" {
		return "array<" + s.Items.Type + ">"
	}
	return s.Type
}

func diffIndexes(before, after []IndexSpec) []IndexChange {
	label := func(spec IndexSpec) string {
		target := spec.Target
		if target == "" {
			target = "records"
		}
		paths := spec.Paths
		if len(paths) == 0 && spec.Path != "" {
			paths = []string{spec.Path}
		}
		text := target + ":" + strings.Join(paths, ",")
		if spec.Unique {
			text += " (unique)"
		}
		if spec.ExpireAfterSeconds > 0 {
			text += fmt.Sprintf(" (ttl=%ds)", spec.ExpireAfterSeconds)
		}
		return text
	}
	beforeSet := map[string]bool{}
	afterSet := map[string]bool{}
	for _, spec := range before {
		beforeSet[label(spec)] = true
	}
	for _, spec := range after {
		afterSet[label(spec)] = true
	}
	changes := []IndexChange{}
	for spec := range afterSet {
		if !beforeSet[spec] {
			changes = append(changes, IndexChange{Change: "added", Spec: spec})
		}
	}
	for spec := range beforeSet {
		if !afterSet[spec] {
			changes = append(changes, IndexChange{Change: "removed", Spec: spec})
		}
	}
	sort.Slice(changes, func(i, j int) bool {
		if changes[i].Change != changes[j].Change {
			return changes[i].Change < changes[j].Change
		}
		return changes[i].Spec < changes[j].Spec
	})
	return changes
}

func (s *Service) ListRevisions(ctx context.Context, kind, id string, page, size int) (MetadataRevisionPage, error) {
	if !isTrackedMetaKind(kind) || !ValidID(id) {
		return MetadataRevisionPage{}, ErrInvalid
	}
	page, size = pageBounds(page, size)
	if size > 200 {
		size = 200
	}
	ck := canonicalKind(kind)
	head, err := repo.NewUnsMetaRepo(ctx).Get(ctx, id, true, ck)
	if err != nil {
		return MetadataRevisionPage{}, err
	}
	rows, total, err := repo.NewUnsMetaRevisionRepo(ctx).List(ctx, ck, id, page, size)
	if err != nil {
		return MetadataRevisionPage{}, err
	}
	hasHead := false
	items := make([]MetadataRevisionItem, 0, len(rows)+1)
	for _, row := range rows {
		if row.Revision == head.Revision {
			hasHead = true
		}
		items = append(items, MetadataRevisionItem{
			Kind:         row.Kind,
			MetaID:       row.MetaID,
			Revision:     row.Revision,
			Action:       row.Action,
			DeletedAt:    row.DeletedAt,
			Document:     row.Document,
			Summary:      row.Summary,
			OperatorID:   row.OperatorID,
			OperatorName: row.OperatorName,
			ChangeReason: row.ChangeReason,
			CreatedAt:    row.CreatedAt,
		})
	}
	// Pre-upgrade objects without any stored snapshot still expose their current
	// head revision on page 1 so the UI always displays a concrete baseline.
	if total == 0 && !hasHead {
		total = 1
		if page == 1 {
			stamp := head.UpdatedAt
			if stamp <= 0 {
				stamp = head.CreatedAt
			}
			items = append(items, MetadataRevisionItem{
				Kind:         ck,
				MetaID:       head.ID,
				Revision:     head.Revision,
				Action:       "backfill",
				DeletedAt:    head.DeletedAt,
				Document:     head.Data,
				Summary:      json.RawMessage(`{}`),
				OperatorID:   "system",
				OperatorName: "system",
				CreatedAt:    stamp,
				Synthesized:  true,
			})
		}
	}
	return MetadataRevisionPage{
		Kind:            ck,
		ID:              id,
		CurrentRevision: head.Revision,
		DeletedAt:       head.DeletedAt,
		Total:           total,
		Page:            page,
		Size:            size,
		Items:           items,
	}, nil
}

func (s *Service) loadRevisionSnapshot(ctx context.Context, kind, id string, revision int64) (json.RawMessage, error) {
	ck := canonicalKind(kind)
	row, err := repo.NewUnsMetaRevisionRepo(ctx).Get(ctx, ck, id, revision)
	if err == nil {
		return row.Document, nil
	}
	if !errors.Is(err, repo.ErrNotFound) {
		return nil, err
	}
	head, headErr := repo.NewUnsMetaRepo(ctx).Get(ctx, id, true, ck)
	if headErr != nil {
		return nil, headErr
	}
	if head.Revision == revision {
		return head.Data, nil
	}
	return nil, repo.ErrNotFound
}

func (s *Service) DiffRevisions(ctx context.Context, kind, id string, fromRev, toRev int64) (MetadataRevisionDiff, error) {
	if !isTrackedMetaKind(kind) || !ValidID(id) || fromRev <= 0 || toRev <= 0 {
		return MetadataRevisionDiff{}, ErrInvalid
	}
	ck := canonicalKind(kind)
	fromRaw, err := s.loadRevisionSnapshot(ctx, ck, id, fromRev)
	if err != nil {
		return MetadataRevisionDiff{}, err
	}
	toRaw, err := s.loadRevisionSnapshot(ctx, ck, id, toRev)
	if err != nil {
		return MetadataRevisionDiff{}, err
	}
	var fromDoc, toDoc Document
	if err := decodeNumbers(fromRaw, &fromDoc); err != nil {
		return MetadataRevisionDiff{}, err
	}
	if err := decodeNumbers(toRaw, &toDoc); err != nil {
		return MetadataRevisionDiff{}, err
	}
	return MetadataRevisionDiff{
		Kind:         ck,
		ID:           id,
		FromRevision: fromRev,
		ToRevision:   toRev,
		FromDocument: fromRaw,
		ToDocument:   toRaw,
		Diff:         ComputeMetadataDiff(fromDoc, toDoc),
	}, nil
}

// RollbackRevision restores a metadata object to a historical revision by
// creating a new forward revision (expectedRevision + 1) after full validation.
func (s *Service) RollbackRevision(ctx context.Context, kind, id string, targetRevision, expectedRevision int64, reason string) (repo.UnsMeta, MetadataDiff, error) {
	if !isTrackedMetaKind(kind) || !ValidID(id) || targetRevision <= 0 || expectedRevision <= 0 || common.ExceedDescLimit(reason) {
		return repo.UnsMeta{}, MetadataDiff{}, ErrInvalid
	}
	ck := canonicalKind(kind)
	domainKind := storageToDomainKind(ck)
	var saved repo.UnsMeta
	var diff MetadataDiff
	err := repo.NewUnsMetaRepo(ctx).Transaction(ctx, func(tx *gorm.DB) error {
		if err := lockMetadata(tx, false); err != nil {
			return err
		}
		txCtx := repo.WithUnsTransaction(ctx, tx)
		head, err := repo.NewUnsMetaRepo(tx).Get(txCtx, id, true, ck)
		if err != nil {
			return err
		}
		if head.MountID != nil {
			return repo.ErrMountedReadOnly
		}
		if head.DeletedAt != 0 || head.Revision != expectedRevision {
			return repo.ErrConflict
		}
		if targetRevision == head.Revision {
			return ErrInvalid
		}
		targetRow, err := repo.NewUnsMetaRevisionRepo(tx).Get(txCtx, ck, id, targetRevision)
		if err != nil {
			return err
		}
		oldDoc, err := decode(head)
		if err != nil {
			return err
		}
		var targetDoc Document
		if err := decodeNumbers(targetRow.Document, &targetDoc); err != nil {
			return err
		}
		targetDoc.DirectoryTrashID = ""
		targetDoc.PurgeJobID = ""
		targetDoc.NodeType = ""
		targetDoc.Retired = oldDoc.Retired
		if err := targetDoc.Validate(domainKind); err != nil {
			return err
		}
		if err := validateNamespaceName(txCtx, tx, id, domainKind, targetDoc, head.OriginNodeID); err != nil {
			return err
		}
		if err := validateReferences(txCtx, tx, id, targetDoc, false); err != nil {
			return err
		}
		if ck == "collection" {
			modeChanged := oldDoc.SampleSchemaMode != targetDoc.SampleSchemaMode
			if modeChanged || !reflect.DeepEqual(oldDoc.RecordSchema, targetDoc.RecordSchema) || !reflect.DeepEqual(oldDoc.SampleSchema, targetDoc.SampleSchema) {
				records := tx.Model(&repo.UnsRecord{}).Where("collection_id = ?", id)
				if modeChanged {
					records = records.Unscoped()
				}
				var record repo.UnsRecord
				recordErr := records.Select("id").Take(&record).Error
				if recordErr != nil && !errors.Is(recordErr, gorm.ErrRecordNotFound) {
					return recordErr
				}
				if recordErr == nil {
					if modeChanged || !compatibleSchema(oldDoc.SampleSchema, targetDoc.SampleSchema) {
						return ErrSchemaInUse
					}
					if !compatibleSchema(oldDoc.RecordSchema, targetDoc.RecordSchema) {
						if _, checkErr := checkReplacementRecords(txCtx, tx, id, targetDoc.RecordSchema); checkErr != nil {
							return ErrSchemaInUse
						}
					}
				}
				var topics []repo.UnsMeta
				if err := tx.Where("kind = 'topic' AND deleted_at = 0").Find(&topics).Error; err != nil {
					return err
				}
				for _, topic := range topics {
					d, err := decode(topic)
					if err != nil {
						return err
					}
					if d.CollectionID == id && !d.columnsMatch(targetDoc) {
						return ErrReferenced
					}
					for _, field := range d.Fields {
						if field.CollectionID == id {
							schema := targetDoc.RecordSchema
							if field.Kind == "sample" {
								schema, err = boundSampleSchema(txCtx, tx, targetDoc, field)
								if err != nil {
									return err
								}
							}
							if !schemaField(schema, field.FieldPath) {
								return ErrReferenced
							}
						}
					}
				}
			}
			if err := scheduleQueryIndexes(tx, id, targetDoc, true); err != nil {
				return err
			}
		}
		raw, err := json.Marshal(targetDoc)
		if err != nil {
			return err
		}
		now := time.Now().UnixMilli()
		saved = repo.UnsMeta{
			ID:           id,
			Kind:         domainKind,
			StorageKind:  ck,
			OriginNodeID: head.OriginNodeID,
			Data:         raw,
			Revision:     head.Revision + 1,
			CreatedAt:    head.CreatedAt,
			UpdatedAt:    now,
		}
		beforeHead := head
		if err := tx.Model(&head).Updates(map[string]any{"data": raw, "revision": saved.Revision, "updated_at": now}).Error; err != nil {
			return err
		}
		diff = ComputeMetadataDiff(oldDoc, targetDoc)
		diff.RolledBackFrom = beforeHead.Revision
		diff.RolledBackTo = targetRevision
		finalReason := strings.TrimSpace(reason)
		if finalReason == "" {
			finalReason = fmt.Sprintf("Rollback to v%d", targetRevision)
		}
		return appendMetaRevision(WithChangeReason(txCtx, finalReason), tx, beforeHead, saved, "rollback", diff)
	})
	return saved, diff, err
}
