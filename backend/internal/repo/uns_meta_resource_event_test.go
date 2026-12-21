package repo_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestProgramWindowNotificationOrderAndCapacity(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db, ctx := store.UnsDB(), context.Background()
	events := []repo.MetadataResourceEvent{
		{CollectionID: "line-1", RecordID: "a", MessageID: "one", ReceivedAt: 1},
		{CollectionID: "line-2", RecordID: "b", MessageID: "two", ReceivedAt: 2},
		{CollectionID: "line-1", RecordID: "c", MessageID: "three", ReceivedAt: 3},
	}
	var observed []string
	require.NoError(t, repo.ConfigureResourceEventPublisher(db, func(_ context.Context, _, _ string, raw []byte) error {
		var wire struct{ RecordID string }
		require.NoError(t, json.Unmarshal(raw, &wire))
		observed = append(observed, wire.RecordID)
		return nil
	}))
	require.NoError(t, repo.MetadataEventTransaction(ctx, db, func(tx *gorm.DB) error {
		return repo.StageProgramWindowEvents(ctx, tx, events)
	}))
	require.Equal(t, []string{"a", "b", "c"}, observed)

	// Each individual notification fits. A speculative window whose combined
	// payload exceeds the transaction budget must roll back before publishing.
	events = append(events, events...)
	payload := strings.Repeat("x", 850*1024)
	for i := range events {
		events[i].Data = payload
	}
	require.ErrorIs(t, repo.MetadataEventTransaction(ctx, db, func(tx *gorm.DB) error {
		return repo.StageProgramWindowEvents(ctx, tx, events)
	}), repo.ErrInvalidArgument)
	require.Equal(t, []string{"a", "b", "c"}, observed)
}

// 真实 PG 验证提交后通知、最外层回滚、savepoint 回滚与通知失败不回滚数据。
func TestMetadataDirectEventsCommitRollbackAndPublishFailure(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db := store.UnsDB()
	ctx := context.Background()
	collectionID, topicID := uuid.NewString(), uuid.NewString()
	now := time.Now().UnixMilli()
	require.NoError(t, db.Create(&repo.UnsMeta{Kind: "collection", ID: collectionID, Data: json.RawMessage(`{"name":"Direct events"}`), Revision: 1, CreatedAt: now, UpdatedAt: now}).Error)
	doc, _ := json.Marshal(map[string]any{"name": "Events", "viewMode": "records", "collectionId": collectionID})
	require.NoError(t, db.Create(&repo.UnsMeta{ID: topicID, Kind: "topic", Data: doc, Revision: 1, CreatedAt: now, UpdatedAt: now}).Error)
	event := repo.MetadataResourceEvent{MessageID: "original", CollectionID: collectionID, RecordID: "pump-1", ReceivedAt: now, Data: map[string]any{"value": 4}, Change: "record"}
	inside, offline := false, false
	var ids []string
	require.NoError(t, repo.ConfigureResourceEventPublisher(db, func(_ context.Context, subject, id string, raw []byte) error {
		require.False(t, inside, "must not publish while transaction body is running")
		var count int64
		require.NoError(t, db.Model(&repo.UnsRecord{}).Where("collection_id=?", collectionID).Count(&count).Error)
		require.EqualValues(t, 1, count, "a separate connection observes committed data")
		require.Contains(t, subject, "tier0.events.topic.meta-")
		ids = append(ids, id)
		if offline {
			return errors.New("NATS unavailable")
		}
		return nil
	}))
	abort := errors.New("rollback")
	require.ErrorIs(t, repo.MetadataEventTransaction(ctx, db, func(tx *gorm.DB) error {
		require.NoError(t, repo.EnqueueMetadataResourceEvents(ctx, tx, event))
		return abort
	}), abort)
	require.Empty(t, ids)
	require.NoError(t, repo.MetadataEventTransaction(ctx, db, func(tx *gorm.DB) error {
		inside = true
		defer func() { inside = false }()
		require.NoError(t, tx.Create(&repo.UnsRecord{CollectionID: collectionID, ID: "pump-1", Data: json.RawMessage(`{"value":4}`), Revision: 1, CreatedAt: now, UpdatedAt: now}).Error)
		require.ErrorIs(t, repo.NewUnsMetaRepo(tx).Transaction(ctx, func(child *gorm.DB) error {
			e := event
			e.MessageID = "rolled-back-child"
			require.NoError(t, repo.EnqueueMetadataResourceEvents(ctx, child, e))
			return abort
		}), abort)
		require.Empty(t, ids)
		return repo.EnqueueMetadataResourceEvents(ctx, tx, event)
	}))
	require.Len(t, ids, 2, "Collection and records Topic each receive a direct event")
	offline = true
	require.NoError(t, repo.MetadataEventTransaction(ctx, db, func(tx *gorm.DB) error {
		if err := tx.Model(&repo.UnsRecord{}).Where("collection_id=? AND id='pump-1'", collectionID).Update("revision", 2).Error; err != nil {
			return err
		}
		event.MessageID = "second"
		return repo.EnqueueMetadataResourceEvents(ctx, tx, event)
	}), "notification failure is not a failed business write")
	require.Len(t, ids, 4)
	var row repo.UnsRecord
	require.NoError(t, db.Where("collection_id=?", collectionID).Take(&row).Error)
	require.EqualValues(t, 2, row.Revision)
	require.ErrorIs(t, db.Transaction(func(tx *gorm.DB) error {
		return repo.NewUnsMetaRepo(tx).Transaction(ctx, func(child *gorm.DB) error { return repo.EnqueueMetadataResourceEvents(ctx, child, event) })
	}), repo.ErrInvalidArgument, "an unobservable outer commit cannot publish prematurely")
	require.Len(t, ids, 4, "there is no pending event to flush after NATS recovers")
	var restartedIDs []string
	require.NoError(t, repo.ConfigureResourceEventPublisher(db.Session(&gorm.Session{}), func(_ context.Context, _ string, id string, _ []byte) error {
		restartedIDs = append(restartedIDs, id)
		return nil
	}))
	event.MessageID = "after-worker-restart"
	require.NoError(t, repo.MetadataEventTransaction(ctx, db, func(tx *gorm.DB) error {
		return repo.EnqueueMetadataResourceEvents(ctx, tx, event)
	}))
	require.Len(t, restartedIDs, 2, "existing sessions publish through the replacement transport")
	require.Len(t, ids, 4, "a restarted Worker must not keep publishing through its closed predecessor")
}
