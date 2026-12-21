package unsv2

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"backend/internal/contextx"
	"backend/internal/domain/audit"
	"backend/internal/domain/common"
	"backend/internal/domain/unsmeta"
	"backend/internal/repo"
)

type metadataAuditCaptureKey struct{}

type metadataAuditEntry struct {
	kind     string
	action   string
	resID    string
	resName  string
	before   map[string]any
	after    map[string]any
	revision int64
}

type metadataAuditCollector struct {
	entries []metadataAuditEntry
}

func withMetadataAuditCollector(ctx context.Context) (context.Context, *metadataAuditCollector) {
	c := &metadataAuditCollector{}
	return context.WithValue(ctx, metadataAuditCaptureKey{}, c), c
}

func captureMetadataAudit(ctx context.Context, entry metadataAuditEntry) {
	if c, ok := ctx.Value(metadataAuditCaptureKey{}).(*metadataAuditCollector); ok && c != nil {
		c.entries = append(c.entries, entry)
	}
}

func flushMetadataAudit(ctx context.Context, c *metadataAuditCollector) {
	if c == nil || len(c.entries) == 0 {
		return
	}
	svc := audit.New(ctx)
	if len(c.entries) == 1 {
		e := c.entries[0]
		biz := metadataAuditBusinessType(e.action)
		detail := map[string]any{
			"kind":     e.kind,
			"action":   e.action,
			"revision": e.revision,
		}
		if e.before != nil {
			detail["before"] = e.before
		}
		if e.after != nil {
			detail["after"] = e.after
		}
		svc.Record(ctx, audit.RecordInput{
			ScopeType:    audit.ScopeTypePlatform,
			ResType:      audit.ResTypeUNS,
			ResID:        e.resID,
			ResName:      e.resName,
			BusinessType: biz,
			Detail:       detail,
		})
		return
	}
	items := make([]map[string]any, 0, len(c.entries))
	for _, e := range c.entries {
		items = append(items, map[string]any{
			"kind":     e.kind,
			"action":   e.action,
			"id":       e.resID,
			"name":     e.resName,
			"revision": e.revision,
		})
	}
	first := c.entries[0]
	svc.Record(ctx, audit.RecordInput{
		ScopeType:    audit.ScopeTypePlatform,
		ResType:      audit.ResTypeUNS,
		ResID:        first.resID,
		ResName:      first.resName,
		BusinessType: metadataAuditBusinessType(first.action),
		Detail: map[string]any{
			"kind":  first.kind,
			"count": len(c.entries),
			"items": items,
		},
	})
}

func metadataAuditBusinessType(action string) string {
	switch action {
	case "insertOne", "insertMany":
		return audit.BizCreate
	case "updateOne", "updateMany", "findOneAndUpdate":
		return audit.BizUpdate
	case "replaceOne", "findOneAndReplace":
		return audit.BizReplace
	case "deleteOne", "deleteMany", "findOneAndDelete":
		return audit.BizMoveToRecycleBin
	case "restore", "restoreOne":
		return audit.BizRestore
	default:
		return audit.BizUpdate
	}
}

func decodeAuditDocMap(raw json.RawMessage) (map[string]any, string) {
	if len(raw) == 0 {
		return nil, ""
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, ""
	}
	delete(m, "audit")
	delete(m, "nodeType")
	name, _ := m["name"].(string)
	return m, name
}

func requireMetadataRevisionAccess(ctx context.Context, write bool) error {
	actor, ok := contextx.SubjectFrom(ctx)
	if !ok || !contextx.HasIdentity(actor) {
		return problem("UNAUTHENTICATED", "authentication required")
	}
	if metadataAppCredential(actor) {
		return problem("FORBIDDEN", "App credentials cannot access metadata revision history")
	}
	if write {
		if actor.AuthType == "apiKey" && actor.APIKeyPermission == "read_only" {
			return problem("FORBIDDEN", "read-only API keys cannot rollback metadata")
		}
		return require(ctx, "uns.write")
	}
	return require(ctx, "uns.read")
}

func (s *Service) MetadataRevisionsList(ctx context.Context, raw []byte) (any, error) {
	if err := requireMetadataRevisionAccess(ctx, false); err != nil {
		return nil, err
	}
	var req struct {
		Kind string `json:"kind"`
		ID   string `json:"id"`
		Page int    `json:"page"`
		Size int    `json:"size"`
	}
	if err := Decode(raw, &req); err != nil {
		return nil, err
	}
	if !metadataKind(req.Kind) || !unsmeta.ValidID(req.ID) {
		return nil, invalid("kind/id", "valid kind (directory/topic/collection) and id required")
	}
	page, err := s.metadata.ListRevisions(ctx, req.Kind, req.ID, req.Page, req.Size)
	if err != nil {
		return nil, mapMetadataRevisionError(err)
	}
	return page, nil
}

func (s *Service) MetadataRevisionsDiff(ctx context.Context, raw []byte) (any, error) {
	if err := requireMetadataRevisionAccess(ctx, false); err != nil {
		return nil, err
	}
	var req struct {
		Kind         string `json:"kind"`
		ID           string `json:"id"`
		FromRevision int64  `json:"fromRevision"`
		ToRevision   int64  `json:"toRevision"`
	}
	if err := Decode(raw, &req); err != nil {
		return nil, err
	}
	if !metadataKind(req.Kind) || !unsmeta.ValidID(req.ID) || req.FromRevision <= 0 || req.ToRevision <= 0 {
		return nil, invalid("request", "valid kind, id, fromRevision and toRevision required")
	}
	diff, err := s.metadata.DiffRevisions(ctx, req.Kind, req.ID, req.FromRevision, req.ToRevision)
	if err != nil {
		return nil, mapMetadataRevisionError(err)
	}
	return diff, nil
}

func (s *Service) MetadataRevisionsRollback(ctx context.Context, raw []byte) (any, error) {
	if err := requireMetadataRevisionAccess(ctx, true); err != nil {
		return nil, err
	}
	var req struct {
		Kind             string `json:"kind"`
		ID               string `json:"id"`
		TargetRevision   int64  `json:"targetRevision"`
		ExpectedRevision int64  `json:"expectedRevision"`
		ChangeReason     string `json:"changeReason"`
	}
	if err := Decode(raw, &req); err != nil {
		return nil, err
	}
	if !metadataKind(req.Kind) || !unsmeta.ValidID(req.ID) || req.TargetRevision <= 0 || req.ExpectedRevision <= 0 {
		return nil, invalid("request", "valid kind, id, targetRevision and expectedRevision required")
	}
	if common.ExceedDescLimit(req.ChangeReason) {
		return nil, invalid("changeReason", "changeReason exceeds maximum length")
	}
	beforeRow, _ := repo.NewUnsMetaRepo(ctx).Get(ctx, req.ID, true, req.Kind)
	beforeMap, _ := decodeAuditDocMap(beforeRow.Data)

	saved, diff, err := s.metadata.RollbackRevision(ctx, req.Kind, req.ID, req.TargetRevision, req.ExpectedRevision, strings.TrimSpace(req.ChangeReason))
	if err != nil {
		return nil, mapMetadataRevisionError(err)
	}
	afterMap, name := decodeAuditDocMap(saved.Data)
	audit.New(ctx).Record(ctx, audit.RecordInput{
		ScopeType:    audit.ScopeTypePlatform,
		ResType:      audit.ResTypeUNS,
		ResID:        saved.ID,
		ResName:      name,
		BusinessType: audit.BizRollback,
		Detail: map[string]any{
			"kind":           req.Kind,
			"before":         beforeMap,
			"after":          afterMap,
			"revision":       saved.Revision,
			"rolledBackFrom": req.ExpectedRevision,
			"rolledBackTo":   req.TargetRevision,
			"changeReason":   strings.TrimSpace(req.ChangeReason),
			"changedFields":  diff.ChangedFields,
		},
	})
	doc, err := metadataRowDocument(ctx, saved, nil)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"status":       "committed",
		"rolledBackTo": req.TargetRevision,
		"meta":         doc,
		"diff":         diff,
	}, nil
}

func mapMetadataRevisionError(err error) error {
	switch {
	case errors.Is(err, repo.ErrNotFound):
		return problem("NOT_FOUND", "metadata or target revision not found")
	case errors.Is(err, repo.ErrConflict):
		return problem("VERSION_CONFLICT", "metadata revision changed or target is archived")
	case errors.Is(err, repo.ErrMountedReadOnly):
		return problem("FORBIDDEN", "mounted metadata is read-only")
	case errors.Is(err, unsmeta.ErrSchemaInUse):
		return problem("SCHEMA_CONFLICT", "existing records or samples are incompatible with the target revision schema")
	case errors.Is(err, unsmeta.ErrReferenced):
		return problem("REFERENCE_CONFLICT", "referenced fields cannot be removed by rollback")
	case errors.Is(err, unsmeta.ErrInvalid), errors.Is(err, unsmeta.ErrSchema), errors.Is(err, unsmeta.ErrCycle):
		return invalid("request", err.Error())
	default:
		return err
	}
}
