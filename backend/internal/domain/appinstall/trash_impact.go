package appinstall

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"backend/internal/repo"
)

type TrashReference struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
	Name string `json:"name"`
}
type TrashCollection struct {
	ID         string           `json:"id"`
	Name       string           `json:"name"`
	Archived   bool             `json:"archived"`
	References []TrashReference `json:"references"`
}
type TrashImpact struct {
	Collections []TrashCollection `json:"collections"`
	Digest      string            `json:"digest"`
}

func (m *Management) TrashImpact(ctx context.Context, appID string) (TrashImpact, error) {
	if !sessionPermission(ctx, "uns.app.manage") {
		return TrashImpact{}, forbiddenRequest("App management permission required")
	}
	var count int64
	if err := repo.GetUnsConn(ctx).Table("uns_meta").Where(trashableAppDefinitions).Where("id=?", appID).Count(&count).Error; err != nil {
		return TrashImpact{}, err
	}
	if count == 0 {
		return TrashImpact{}, repo.ErrNotFound
	}
	return readTrashImpact(ctx, appID)
}

// Use configured targets, draft manifests and the currently active release. Past deployments,
// free-form scripts, credentials and cloud-only bindings are not local Collection references.
func readTrashImpact(ctx context.Context, appID string) (TrashImpact, error) {
	var rows []struct {
		ID, Name, Kind, RefID, RefName string
		Archived                       bool
	}
	err := repo.GetUnsConn(ctx).Raw(`WITH owned AS (
  SELECT id,data->>'name' AS name,deleted_at<>0 AND native_app_trash_revision<>revision AS archived
  FROM uns_meta WHERE kind='collection' AND native_owner_app=? AND mount_id IS NULL
 ), source_bindings AS (
  SELECT s.id,s.data->>'name' AS name,b.key AS stream_id,b.value AS binding FROM uns_meta s
  CROSS JOIN LATERAL jsonb_each(CASE WHEN jsonb_typeof(s.data#>'{config,streams}')='object' THEN s.data#>'{config,streams}' ELSE '{}'::jsonb END) b
  WHERE s.kind='source' AND s.deleted_at=0 AND COALESCE(b.value->>'deletedAt','0')='0'
 ), streams AS (
  SELECT id,data->>'name' AS name,data FROM uns_meta WHERE kind='stream' AND deleted_at=0
  UNION ALL SELECT stream_id,binding->>'name',binding FROM source_bindings
   WHERE binding->>'model' IN ('script','program','publish','subscribe','request-reply')
 ), manifests AS (
  SELECT id,name,data->'draftManifest' AS manifest FROM streams
  UNION ALL SELECT id,name,(data->'versions'->(data->>'activeVersion'))->'programManifest' FROM streams
   WHERE COALESCE(data->>'activeVersion','0')<>'0'
  UNION ALL
  SELECT s.id,s.name,p.data->'programManifest' FROM streams s JOIN uns_meta p ON p.kind='source_plan' AND p.data->>'streamId'=s.id
   AND (p.id=s.data->>'activeVersion' OR p.data->>'release'=s.data->>'activeVersion') WHERE COALESCE(s.data->>'activeVersion','0')<>'0'
 ), refs(kind,id,name,target) AS (
  SELECT 'app',id,data->>'name',jsonb_path_query(data,'$.collections[*].collectionId') #>> '{}' FROM uns_meta WHERE kind='app' AND deleted_at=0 AND id<>?
  UNION ALL SELECT 'topic',id,data->>'name',data->>'collectionId' FROM uns_meta WHERE kind='topic' AND deleted_at=0
  UNION ALL SELECT 'topic',id,data->>'name',jsonb_path_query(data,'$.fields[*].collectionId') #>> '{}' FROM uns_meta WHERE kind='topic' AND deleted_at=0
  UNION ALL SELECT 'source',b.id,b.name,v.target FROM source_bindings b CROSS JOIN LATERAL (VALUES
    (binding#>>'{target,collectionId}'), (binding->>'collectionId'), (binding#>>'{mapping,collectionId}'), (binding#>>'{metadataTarget,collectionId}'), (binding#>>'{document,metadataTarget,collectionId}'),
    ((binding->'versions'->(binding->>'activeVersion'))#>>'{document,metadataTarget,collectionId}')) v(target)
  UNION ALL SELECT 'stream',id,name,data#>>'{document,metadataTarget,collectionId}' FROM streams
  UNION ALL SELECT 'stream',id,name,t->>'collectionId' FROM manifests
    CROSS JOIN LATERAL jsonb_path_query(manifest,'$.topics[*]') t WHERE COALESCE(t->>'location','')<>'cloud'
  UNION ALL SELECT 'stream',id,name,b->>'collectionId' FROM manifests
    CROSS JOIN LATERAL jsonb_path_query(manifest,'$._unsBindings[*]') b WHERE COALESCE(b#>>'{reference,location}','')<>'cloud'
 )
 SELECT DISTINCT o.id,o.name,o.archived,r.kind,r.id AS ref_id,r.name AS ref_name FROM owned o
 LEFT JOIN refs r ON r.target=o.id ORDER BY o.id,r.kind,ref_id,ref_name`, appID, appID).Scan(&rows).Error
	out := TrashImpact{Collections: []TrashCollection{}}
	if err != nil {
		return out, err
	}
	for _, r := range rows {
		n := len(out.Collections)
		if n == 0 || out.Collections[n-1].ID != r.ID {
			out.Collections = append(out.Collections, TrashCollection{ID: r.ID, Name: r.Name, Archived: r.Archived, References: []TrashReference{}})
		}
		if r.Kind != "" {
			c := &out.Collections[len(out.Collections)-1]
			c.References = append(c.References, TrashReference{Kind: r.Kind, ID: r.RefID, Name: r.RefName})
		}
	}
	raw, err := json.Marshal(out.Collections)
	if err != nil {
		return out, err
	}
	sum := sha256.Sum256(raw)
	out.Digest = hex.EncodeToString(sum[:])
	return out, nil
}

func checkTrashImpact(ctx context.Context, id, expected string) error {
	// Older clients only supply the App revision.
	if expected == "" {
		return nil
	}
	impact, err := readTrashImpact(ctx, id)
	if err != nil {
		return err
	}
	if expected != impact.Digest {
		return &requestError{status: 409, message: "App trash impact changed; review the affected Collections again"}
	}
	return nil
}
