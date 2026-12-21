package unsmeta

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sync"

	"backend/internal/repo"
	"backend/internal/unsref"
	"gorm.io/gorm"
)

const sampleAdmissionPlugin = "uns-sample-admission-cache"
const sampleAdmissionMaxEntries = 1024
const sampleAdmissionMaxBytes = 16 << 20
const sampleAdmissionMaxEntryBytes = 256 << 10

type cachedSampleCollection struct {
	id       string
	digest   string
	document Document
	bytes    int
}

type sampleAdmissionCache struct {
	mu      sync.Mutex
	entries map[string]*list.Element
	order   list.List
	bytes   int
}

func (*sampleAdmissionCache) Name() string              { return sampleAdmissionPlugin }
func (*sampleAdmissionCache) Initialize(*gorm.DB) error { return nil }

func ConfigureSampleAdmissionCache(db *gorm.DB) error {
	if db == nil {
		return repo.ErrInvalidArgument
	}
	return db.Use(&sampleAdmissionCache{entries: make(map[string]*list.Element)})
}

func (c *sampleAdmissionCache) get(id string) (cachedSampleCollection, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry := c.entries[id]; entry != nil {
		c.order.MoveToBack(entry)
		return entry.Value.(cachedSampleCollection), true
	}
	return cachedSampleCollection{}, false
}

func (c *sampleAdmissionCache) put(value cachedSampleCollection) {
	if value.bytes <= 0 || value.bytes > sampleAdmissionMaxEntryBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if old := c.entries[value.id]; old != nil {
		c.bytes -= old.Value.(cachedSampleCollection).bytes
		c.order.Remove(old)
		delete(c.entries, value.id)
	}
	for len(c.entries) >= sampleAdmissionMaxEntries || c.bytes+value.bytes > sampleAdmissionMaxBytes {
		old := c.order.Front()
		if old == nil {
			return
		}
		entry := old.Value.(cachedSampleCollection)
		c.bytes -= entry.bytes
		delete(c.entries, entry.id)
		c.order.Remove(old)
	}
	c.entries[value.id] = c.order.PushBack(value)
	c.bytes += value.bytes
}

func cachedWritableLocalSampleCollection(ctx context.Context, tx *gorm.DB, id string) (Document, repo.CollectionStoragePolicy, bool, error) {
	if tx == nil || tx.Config == nil || tx.Dialector == nil || tx.Dialector.Name() != "postgres" {
		return Document{}, repo.CollectionStoragePolicy{}, false, nil
	}
	cache, _ := tx.Config.Plugins[sampleAdmissionPlugin].(*sampleAdmissionCache)
	if cache == nil {
		return Document{}, repo.CollectionStoragePolicy{}, false, nil
	}
	if !ValidID(id) {
		return Document{}, repo.CollectionStoragePolicy{}, true, ErrInvalid
	}
	if unsref.IsStreamRuntimeID(id) {
		return Document{}, repo.CollectionStoragePolicy{}, true, repo.ErrNotFound
	}
	cached, found := cache.get(id)
	var row struct {
		ID           string
		OriginNodeID string
		MountID      *string
		Digest       string
		Data         json.RawMessage
		CenterID     string
	}
	result := tx.WithContext(ctx).Raw(`WITH current AS MATERIALIZED (
 SELECT id,origin_node_id,mount_id,data,encode(sha256(convert_to(data::text,'UTF8')),'hex') AS digest
 FROM public.uns_meta WHERE kind='collection' AND id=? AND deleted_at=0
)
SELECT id,origin_node_id,mount_id,digest,CASE WHEN digest=? THEN NULL ELSE data END AS data,
 COALESCE((SELECT center_id FROM public.uns_storage_policy WHERE id='edge' AND destination_mode IS NOT NULL),'') AS center_id
FROM current`, id, cached.digest).Scan(&row)
	if result.Error != nil {
		return Document{}, repo.CollectionStoragePolicy{}, true, result.Error
	}
	if result.RowsAffected == 0 {
		return Document{}, repo.CollectionStoragePolicy{}, true, repo.ErrNotFound
	}
	if row.CenterID != "" {
		return Document{}, repo.CollectionStoragePolicy{}, false, nil
	}
	if row.MountID != nil {
		return Document{}, repo.CollectionStoragePolicy{}, true, repo.ErrMountedReadOnly
	}
	if err := repo.CheckCollectionDataWrite(ctx, repo.UnsMeta{ID: row.ID, OriginNodeID: row.OriginNodeID}); err != nil {
		return Document{}, repo.CollectionStoragePolicy{}, true, err
	}
	if found && cached.digest == row.Digest {
		return cached.document, repo.CollectionStoragePolicy{CollectionID: id, Mode: "local"}, true, nil
	}
	var doc Document
	if err := decodeNumbers(row.Data, &doc); err != nil {
		return Document{}, repo.CollectionStoragePolicy{}, true, err
	}
	sum := sha256.Sum256(row.Data)
	if hex.EncodeToString(sum[:]) == row.Digest {
		cache.put(cachedSampleCollection{id: id, digest: row.Digest, document: doc, bytes: len(row.Data)})
	}
	return doc, repo.CollectionStoragePolicy{CollectionID: id, Mode: "local"}, true, nil
}

func cachedLocalSampleParents(ctx context.Context, tx *gorm.DB, collectionID string, doc Document, samples []SampleInput, insertedKeys map[repo.SampleKey]struct{}) ([]sampleParentRow, repo.CollectionStoragePolicy, bool, error) {
	if tx == nil || tx.Config == nil || tx.Dialector == nil || tx.Dialector.Name() != "postgres" {
		return nil, repo.CollectionStoragePolicy{}, false, nil
	}
	if cache, _ := tx.Config.Plugins[sampleAdmissionPlugin].(*sampleAdmissionCache); cache == nil {
		return nil, repo.CollectionStoragePolicy{}, false, nil
	}
	ids := make([]string, 0, len(samples))
	seen := make(map[string]struct{}, len(samples))
	for _, sample := range samples {
		if _, ok := seen[sample.RecordID]; !ok {
			seen[sample.RecordID] = struct{}{}
			ids = append(ids, sample.RecordID)
		}
	}
	if len(ids) == 0 {
		return nil, repo.CollectionStoragePolicy{}, false, nil
	}
	raw, err := json.Marshal(ids)
	if err != nil {
		return nil, repo.CollectionStoragePolicy{}, true, err
	}
	versionFields := `0::bigint AS revision,''::text AS instance`
	if insertedKeys == nil && doc.SamplePolicy.PublishRealtime() {
		versionFields = `COALESCE(r.revision,0) AS revision,COALESCE(r.realtime_instance::text,'legacy') AS instance`
	}
	dataField := `NULL::jsonb AS data`
	if doc.SampleSchemaMode == RecordSampleSchemaMode {
		dataField = `CASE WHEN r.data->'sampleSchema' IS NULL THEN '{}'::jsonb ELSE jsonb_build_object('sampleSchema',r.data->'sampleSchema') END AS data`
	}
	var rows []struct {
		CenterID string
		ID       string
		Data     []byte
		Revision int64
		Instance string
	}
	err = tx.WithContext(ctx).Raw(`WITH policy AS (
 SELECT COALESCE((SELECT center_id FROM public.uns_storage_policy WHERE id='edge' AND destination_mode IS NOT NULL),'') AS center_id
)
SELECT policy.center_id,COALESCE(r.id,'') AS id,`+versionFields+`,`+dataField+`
FROM jsonb_array_elements_text(?::jsonb) AS requested(id) CROSS JOIN policy
LEFT JOIN public.uns_record r ON r.collection_id=? AND r.id=requested.id AND r.deleted_at IS NULL`, string(raw), collectionID).Scan(&rows).Error
	if err != nil {
		return nil, repo.CollectionStoragePolicy{}, true, err
	}
	if len(rows) == 0 {
		return nil, repo.CollectionStoragePolicy{}, true, repo.ErrNotFound
	}
	if rows[0].CenterID != "" {
		return nil, repo.CollectionStoragePolicy{}, false, nil
	}
	parents := make([]sampleParentRow, 0, len(rows))
	for _, row := range rows {
		if row.ID == "" {
			return nil, repo.CollectionStoragePolicy{}, true, repo.ErrNotFound
		}
		parents = append(parents, sampleParentRow{ID: row.ID, Data: row.Data, Revision: row.Revision, Instance: row.Instance})
	}
	return parents, repo.CollectionStoragePolicy{CollectionID: collectionID, Mode: "local"}, true, nil
}
