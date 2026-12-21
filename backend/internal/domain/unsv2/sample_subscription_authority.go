package unsv2

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"

	"backend/internal/contextx"
	"backend/internal/domain/unsmeta"
	"backend/internal/mcpaccess"
	"backend/internal/repo"
)

// SampleSubscriptionOwner derives an opaque owner from authenticated identity, never from request data.
func SampleSubscriptionOwner(subject contextx.Subject) (string, error) {
	if !contextx.HasIdentity(subject) {
		return "", problem("UNAUTHENTICATED", "current identity required")
	}
	raw, err := json.Marshal(struct {
		UserID, KeyID       int64
		Auth, App, Usage    string
		KeyType, MCPGrantID string
	}{subject.UserID, subject.APIKeyID, subject.AuthType, subject.APIKeyAppID, subject.APIKeyUsageType, subject.KeyType, subject.MCPGrantID})
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:]), nil
}

func (s *Service) sampleSubscriptionIdentity(ctx context.Context) (context.Context, string, error) {
	actor, ok := contextx.SubjectFrom(ctx)
	if !ok {
		return ctx, "", problem("UNAUTHENTICATED", "current identity required")
	}
	original, err := SampleSubscriptionOwner(actor)
	if err != nil {
		return ctx, "", err
	}
	if s.refresh == nil {
		return ctx, "", problem("TEMPORARILY_UNAVAILABLE", "current subscription authorization is unavailable")
	}
	current, err := s.refresh(ctx, actor)
	if err != nil {
		return ctx, "", err
	}
	owner, err := SampleSubscriptionOwner(current)
	if err != nil || original != owner {
		return ctx, "", problem("FORBIDDEN", "subscription identity changed")
	}
	bound := contextx.WithSubject(ctx, current)
	if err := require(bound, "uns.read"); err != nil {
		return ctx, "", err
	}
	if current.MCPRestricted && !mcpaccess.Has(current, "uns.read") {
		return ctx, "", problem("FORBIDDEN", "Sample subscriptions require the MCP read scope")
	}
	if strings.EqualFold(strings.TrimSpace(os.Getenv("FLEET_HA_ENABLED")), "true") {
		return ctx, "", problem("TEMPORARILY_UNAVAILABLE", "Sample subscriptions are unavailable in high availability deployments")
	}
	return bound, owner, nil
}

// AuthorizeSampleSubscription refreshes identity before checking the current local Collection and App grant.
func (s *Service) AuthorizeSampleSubscription(ctx context.Context, collectionID string, recordIDs []string) (context.Context, string, error) {
	bound, owner, _, err := s.authorizeSampleRecords(ctx, collectionID, recordIDs, false)
	return bound, owner, err
}

type sampleRecordVersion struct {
	ID       string
	Revision int64
	Instance string
}

func (s *Service) authorizeSampleRecords(ctx context.Context, collectionID string, recordIDs []string, allowEmpty bool) (context.Context, string, map[string]sampleRecordVersion, error) {
	bound, owner, err := s.sampleSubscriptionIdentity(ctx)
	if err != nil {
		return ctx, "", nil, err
	}
	if !unsmeta.ValidID(collectionID) || (!allowEmpty && len(recordIDs) == 0) || len(recordIDs) > 200 {
		return ctx, "", nil, invalid("recordIds", "one Collection and 1 to 200 distinct Record IDs required")
	}
	seen := make(map[string]struct{}, len(recordIDs))
	for _, id := range recordIDs {
		if !unsmeta.ValidID(id) {
			return ctx, "", nil, invalid("recordIds", "valid Record IDs required")
		}
		if _, exists := seen[id]; exists {
			return ctx, "", nil, invalid("recordIds", "unique Record IDs required")
		}
		seen[id] = struct{}{}
	}
	if err := appCollectionAccess(bound, collectionID, "sample:read"); err != nil {
		return ctx, "", nil, err
	}
	if err := repo.RequireLocalCollectionRead(bound, collectionID); err != nil {
		return ctx, "", nil, classify(err)
	}
	doc, err := readDefinition(bound, collectionID)
	if err != nil {
		return ctx, "", nil, err
	}
	if doc.SampleSchema == nil {
		return ctx, "", nil, invalid("collectionId", "Collection has no Sample schema")
	}
	var rows []sampleRecordVersion
	if err := repo.GetUnsConn(bound).Model(&repo.UnsRecord{}).Select("id, revision, COALESCE(realtime_instance::text, 'legacy') AS instance").Where("collection_id = ? AND id IN ?", collectionID, recordIDs).Find(&rows).Error; err != nil {
		return ctx, "", nil, classify(err)
	}
	if len(rows) != len(recordIDs) {
		return ctx, "", nil, problem("NOT_FOUND", "one or more Records are unavailable")
	}
	revisions := make(map[string]sampleRecordVersion, len(rows))
	for _, row := range rows {
		revisions[row.ID] = row
	}
	return bound, owner, revisions, nil
}
