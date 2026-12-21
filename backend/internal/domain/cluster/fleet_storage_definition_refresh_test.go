package cluster

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"backend/internal/domain/unsmeta"
	"backend/internal/repo"

	"github.com/stretchr/testify/require"
)

func TestUnchangedStorageDefinitionRefreshSkipsExclusiveMetadataGate(t *testing.T) {
	store, edge := newTestCluster(t)
	ctx := context.Background()
	const center, node = "refresh-center", "refresh-node"
	var calls atomic.Int32
	var collectionID string
	target := ""
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var cmd struct{ Payload FleetStorageDefinition }
		if err := json.NewDecoder(r.Body).Decode(&cmd); err != nil {
			http.Error(w, "invalid", http.StatusBadRequest)
			return
		}
		calls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"code": http.StatusOK, "data": repo.StorageCollectionMapping{
			CollectionID: cmd.Payload.CollectionID, TargetCollectionID: target,
			SourceRevision: cmd.Payload.Revision, TargetRevision: 1,
		}})
	}))
	defer server.Close()
	configureSampleTestPeer(t, edge, server, center, node, "node")
	edge.fleetTokens = map[string]cachedFleetToken{
		server.URL + "/" + node + "/storage.definition/node//0": {Token: "fixture", ExpiresAt: time.Now().Add(time.Hour).UnixMilli()},
	}
	reply, err := unsmeta.New().CreateCollection(ctx, "", unsmeta.Document{
		Name: "Refresh fixture", RecordSchema: &unsmeta.Schema{Type: "object"},
	})
	require.NoError(t, err)
	row := reply["collection"].(repo.UnsMeta)
	collectionID = row.ID
	target = storageMetadataID(node, collectionID)
	require.NoError(t, store.UnsDB().Exec(`INSERT INTO public.uns_storage_policy
		(id,destination_mode,destination_revision,center_id,destination_updated_at,scope_mode,collection_ids,scope_revision)
		VALUES ('edge','both',1,?,0,'all','[]'::jsonb,1)`, center).Error)
	require.NoError(t, store.UnsDB().Create(&repo.StorageCollectionMapping{
		CollectionID: collectionID, CenterID: center, TargetCollectionID: target,
		SourceRevision: row.Revision, TargetRevision: 1,
	}).Error)

	// A concurrent Sample transaction holds only the shared metadata gate.
	// Refreshing an unchanged mapping must not request the exclusive form, or
	// every new Sample transaction would queue behind it.
	holder := store.UnsDB().Begin()
	require.NoError(t, holder.Exec(`SELECT pg_advisory_xact_lock_shared(814206108)`).Error)
	defer holder.Rollback()
	bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	require.NoError(t, edge.syncStorageDefinitions(bounded, false))
	require.EqualValues(t, 1, calls.Load())

	var mapping repo.StorageCollectionMapping
	require.NoError(t, store.UnsDB().Where("collection_id=?", collectionID).Take(&mapping).Error)
	require.Equal(t, target, mapping.TargetCollectionID)
	require.NotZero(t, mapping.LastSyncAt)
	require.NotZero(t, mapping.LastAttemptAt)
	require.Empty(t, mapping.LastError)
}
