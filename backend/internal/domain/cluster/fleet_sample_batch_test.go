package cluster

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"backend/internal/domain/unsmeta"
	"backend/internal/repo"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type fleetMemberFixture struct {
	store   *repo.Store
	cluster *Service
	ctx     context.Context
	target  string
	policy  repo.CollectionStoragePolicy
	claims  FleetServiceClaims
	stamp   int64
}

func newFleetMemberFixture(t *testing.T, doc unsmeta.Document) fleetMemberFixture {
	t.Helper()
	store, cluster := newTestCluster(t)
	ctx := backgroundCtx()
	cluster.cfg.CollaborationEnabled, cluster.cfg.IdentityDir = true, t.TempDir()
	require.NoError(t, os.Chmod(cluster.cfg.IdentityDir, 0700))
	identity, err := cluster.fleetIdentity()
	require.NoError(t, err)
	if doc.RecordSchema == nil {
		doc.RecordSchema = &unsmeta.Schema{Type: "object"}
	}
	if doc.SampleSchema == nil {
		doc.SampleSchema = &unsmeta.Schema{Type: "object", Properties: map[string]unsmeta.Schema{"value": {Type: "number"}}, Required: []string{"value"}}
	}
	doc.Name = "Fleet member receipts"
	pair, err := unsmeta.New().CreateCollection(ctx, "", doc)
	require.NoError(t, err)
	target := pair["collection"].(repo.UnsMeta).ID
	origin := repo.StorageInboundCollection{NodeID: "member-edge", CollectionID: "member-origin", TargetCollectionID: target}
	require.NoError(t, store.UnsDB().Create(&origin).Error)
	require.NoError(t, store.UnsDB().Model(&repo.UnsMeta{}).Where("id=? AND kind='collection'", target).UpdateColumn("origin_node_id", origin.NodeID).Error)
	return fleetMemberFixture{store: store, cluster: cluster, ctx: ctx, target: target, stamp: time.Now().UnixMilli(),
		policy: repo.CollectionStoragePolicy{CollectionID: origin.CollectionID, Mode: "both", Revision: 1, CenterID: identity.InstallationID, TargetCollectionID: target},
		claims: FleetServiceClaims{Scope: "storage.target", Subject: origin.NodeID, ResourceID: target}}
}

func (f fleetMemberFixture) delivery(event, kind, record string, offset int64, data, sample map[string]any) repo.CollectionStorageDelivery {
	return repo.CollectionStorageDelivery{EventID: event, Kind: kind, Policy: f.policy,
		Value: storageJSON(unsmeta.IngestValue{RecordID: record, Record: data, Sample: sample, Time: f.stamp + offset})}
}

func (f fleetMemberFixture) commit(t *testing.T, deliveries []repo.CollectionStorageDelivery) []map[string]any {
	t.Helper()
	response, err := f.cluster.AcceptCollectionStorage(f.ctx, f.claims, FleetStorageTargetRequest{Action: "commitBatch", ReceiptMode: storageMemberMode, Deliveries: deliveries}, nil)
	require.NoError(t, err)
	reply := response.(map[string]any)
	require.Equal(t, storageMemberMode, reply["receiptMode"])
	return reply["receipts"].([]map[string]any)
}

func TestFleetMemberParentFailureAndRetryableBinding(t *testing.T) {
	f := newFleetMemberFixture(t, unsmeta.Document{})
	deliveries := []repo.CollectionStorageDelivery{
		f.delivery("bad-parent", "create", "bad", 1, map[string]any{"_id": "reserved"}, nil),
		f.delivery("good-parent", "create", "good", 1, map[string]any{}, nil),
		f.delivery("bad-dependent", "upsert", "bad", 2, map[string]any{"value": 1}, nil),
		f.delivery("good-dependent", "upsert", "good", 2, map[string]any{"value": 1}, nil),
	}
	receipts := f.commit(t, deliveries)
	require.Equal(t, "rejected", receipts[0]["status"])
	require.Equal(t, "record", receipts[0]["blockingScope"])
	require.Equal(t, "committed", receipts[1]["status"])
	require.Equal(t, "deferred", receipts[2]["status"])
	require.Equal(t, "DEPENDENCY_REJECTED", receipts[2]["errorCode"])
	require.Equal(t, "committed", receipts[3]["status"])
	var bad repo.UnsRecord
	require.ErrorIs(t, f.store.UnsDB().Where("id=?", "bad").Take(&bad).Error, gorm.ErrRecordNotFound)

	until := time.Now().Add(time.Minute)
	require.NoError(t, f.store.UnsDB().Model(&repo.UnsRecord{}).Where("collection_id=? AND id=?", f.target, "good").UpdateColumn("lock_expires_at", until).Error)
	leased := f.commit(t, []repo.CollectionStorageDelivery{f.delivery("leased-parent", "upsert", "good", 4, map[string]any{"changed": true}, nil)})
	require.Equal(t, "deferred", leased[0]["status"])
	require.Equal(t, "RECORD_LOCKED", leased[0]["errorCode"])
	require.NoError(t, f.store.UnsDB().Where("target_collection_id=?", f.target).Delete(&repo.StorageInboundCollection{}).Error)
	replayed := f.commit(t, deliveries[1:2])
	require.Equal(t, "committed", replayed[0]["status"], "a lost ACK remains provable after unbinding")
	unauthorized := f.commit(t, []repo.CollectionStorageDelivery{f.delivery("unbound", "upsert", "good", 4, map[string]any{"value": 1}, nil)})
	require.Equal(t, "deferred", unauthorized[0]["status"])
	require.Equal(t, "FORBIDDEN", unauthorized[0]["errorCode"])
}

func TestFleetMemberUniqueRecordBarrierAndConstraints(t *testing.T) {
	f := newFleetMemberFixture(t, unsmeta.Document{
		RecordSchema: &unsmeta.Schema{Type: "object", Properties: map[string]unsmeta.Schema{"value": {Type: "number"}}, Required: []string{"value"}},
		Indexes:      []unsmeta.IndexSpec{{Path: "value", Unique: true}},
	})
	value := func(n int) map[string]any { return map[string]any{"value": n} }
	f.commit(t, []repo.CollectionStorageDelivery{f.delivery("unique-parent", "create", "a", 0, value(1), nil)})
	// A preceding failed edit could have released a shared unique value. The
	// next Record must wait, rather than be mislabeled as a permanent conflict.
	bad := f.delivery("failed-release", "upsert", "a", 1, map[string]any{"value": 2, "_id": "reserved"}, nil)
	dependent := f.delivery("claims-old-value", "create", "b", 1, value(1), nil)
	receipts := f.commit(t, []repo.CollectionStorageDelivery{bad, dependent})
	require.Equal(t, "rejected", receipts[0]["status"])
	require.Equal(t, "collection", receipts[0]["blockingScope"])
	require.Equal(t, "deferred", receipts[1]["status"])
	require.Equal(t, "DEPENDENCY_REJECTED", receipts[1]["errorCode"])
	until := time.Now().Add(time.Minute)
	require.NoError(t, f.store.UnsDB().Model(&repo.UnsRecord{}).Where("collection_id=? AND id=?", f.target, "a").UpdateColumn("lock_expires_at", until).Error)
	leased := f.delivery("leased-release", "upsert", "a", 2, value(2), nil)
	receipts = f.commit(t, []repo.CollectionStorageDelivery{leased, dependent})
	require.Equal(t, "deferred", receipts[0]["status"])
	require.Equal(t, "RECORD_LOCKED", receipts[0]["errorCode"])
	require.Equal(t, "DEPENDENCY_PENDING", receipts[1]["errorCode"])
	var count int64
	require.NoError(t, f.store.UnsDB().Model(&repo.UnsRecord{}).Where("id=?", "b").Count(&count).Error)
	require.Zero(t, count)
	// The physical constraint still executes on the ordered path, and its
	// conflict is distinguished from a schema or infrastructure failure.
	require.NoError(t, f.store.UnsDB().Exec(fmt.Sprintf("CREATE UNIQUE INDEX ux_fleet_members_value ON public.uns_record ((data->>'value')) WHERE collection_id='%s' AND deleted_at IS NULL", f.target)).Error)
	receipts = f.commit(t, []repo.CollectionStorageDelivery{dependent})
	require.Equal(t, "rejected", receipts[0]["status"])
	require.Equal(t, "CONFLICT", receipts[0]["errorCode"])
	require.Equal(t, "collection", receipts[0]["blockingScope"])
}

func TestFleetMemberOrderedWritesExceedIsolationBudget(t *testing.T) {
	f := newFleetMemberFixture(t, unsmeta.Document{})
	deliveries := make([]repo.CollectionStorageDelivery, storageMemberMaxAttempts+16)
	for i := range deliveries {
		deliveries[i] = f.delivery(fmt.Sprintf("ordered-%d", i), "upsert", "same-record", int64(i+1), map[string]any{"value": i}, nil)
	}
	for i, receipt := range f.commit(t, deliveries) {
		require.Equal(t, "committed", receipt["status"], "legal ordered member %d is not part of error isolation", i)
	}
	record, err := repo.NewUnsMetaRepo(f.ctx).Record(f.ctx, f.target, "same-record")
	require.NoError(t, err)
	require.EqualValues(t, len(deliveries), record.Revision)
}
