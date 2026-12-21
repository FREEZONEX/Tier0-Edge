// 专用消费者仅领取自己的事件；清理只涉及超期已完成记录，重放仍保持审计幂等。
// Collection 存储覆盖确认、延期、重试顺序和租约边界。
package outbox

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"backend/internal/domain/audit"
	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestDedicatedWorkerAndCompletedRetention(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	s := audit.New(ctx)
	out := repo.NewOutboxRepo(ctx)
	old := time.Now().UTC().Add(-48 * time.Hour)
	for _, event := range []repo.OutboxEvent{
		{EventID: "done-old-audit", EventType: audit.OutboxEventType, Status: "done"},
		{EventID: "done-other", EventType: "business", Status: "done"},
		{EventID: "dead-audit", EventType: audit.OutboxEventType, Status: "dead"},
		{EventID: "pending-audit", EventType: audit.OutboxEventType, Status: "pending", NextRetryTime: time.Now().Add(time.Hour).UnixMilli()},
	} {
		event.Payload = []byte(`{}`)
		event.CreatedTime, event.UpdatedTime = old, old
		require.NoError(t, store.CommonDB().Create(&event).Error)
	}
	event := repo.OutboxEvent{EventID: "audit-replay", EventType: audit.OutboxEventType, Payload: []byte(`{"record":{"userId":1,"resType":"UNS","code":200},"createdTime":"2026-09-06T00:00:00Z"}`)}
	require.NoError(t, out.EnqueueOutbox(ctx, event))
	require.NoError(t, out.EnqueueOutbox(ctx, repo.OutboxEvent{EventID: "business-pending", EventType: "business"}))
	business := NewWorker(ctx)
	business.Register("business", func(context.Context, repo.OutboxEvent) error { return nil })
	count, err := business.drain(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	worker := NewWorker(ctx, WithCompletedRetention(24*time.Hour))
	worker.Register(audit.OutboxEventType, s.Consume)
	count, err = worker.drain(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	deleted, err := worker.pruneCompleted(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, deleted)
	var remaining []string
	require.NoError(t, store.CommonDB().Model(&repo.OutboxEvent{}).Order("event_id").Pluck("event_id", &remaining).Error)
	require.ElementsMatch(t, []string{"done-other", "dead-audit", "pending-audit", "audit-replay", "business-pending"}, remaining)
	// 清理窗口结束后再次收到同一个事件，目标表仍只产生一条审计记录。
	require.NoError(t, store.CommonDB().Model(&repo.OutboxEvent{}).Where("event_id = ?", event.EventID).Update("updated_time", old).Error)
	deleted, err = worker.pruneCompleted(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, deleted)
	require.NoError(t, out.EnqueueOutbox(ctx, event))
	_, err = worker.drain(ctx)
	require.NoError(t, err)
	var auditCount int64
	require.NoError(t, store.CommonDB().Model(&repo.AuditLog{}).Count(&auditCount).Error)
	require.EqualValues(t, 1, auditCount)
	deleted, err = business.pruneCompleted(ctx)
	require.NoError(t, err)
	require.Zero(t, deleted)
}

func TestOutboxCleanupBatchAndFailure(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	out := repo.NewOutboxRepo(ctx)
	require.NoError(t, store.CommonDB().Exec(`INSERT INTO sys_outbox_event(event_id,event_type,status,created_time,updated_time) SELECT 'old-'||n,'audit.record','done',now()-interval '2 days',now()-interval '2 days' FROM generate_series(1,1001) n`).Error)
	count, err := out.PruneCompletedOutbox(ctx, []string{audit.OutboxEventType}, time.Now().Add(-24*time.Hour), 1000)
	require.NoError(t, err)
	require.EqualValues(t, 1000, count)
	count, err = out.PruneCompletedOutbox(ctx, []string{audit.OutboxEventType}, time.Now().Add(-24*time.Hour), 1000)
	require.NoError(t, err)
	require.EqualValues(t, 1, count)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = out.PruneCompletedOutbox(canceled, []string{audit.OutboxEventType}, time.Now(), 1000)
	require.Error(t, err)
	_, err = out.PruneCompletedOutbox(ctx, []string{audit.OutboxEventType}, time.Now(), 1001)
	require.ErrorIs(t, err, repo.ErrInvalidArgument)
	count, err = out.PruneCompletedOutbox(ctx, nil, time.Now(), 1000)
	require.NoError(t, err)
	require.Zero(t, count)
}

func TestStorageBatchFairnessAndOrderedRetry(t *testing.T) {
	testkit.NewTestDB(t)
	ctx := context.Background()
	out := repo.NewStorageOutboxRepo(ctx)
	for _, id := range []string{"a1", "a2", "a3", "a4", "b1", "b2", "b3"} {
		require.NoError(t, out.EnqueueOutbox(ctx, repo.OutboxEvent{EventID: id, EventType: "storage", AggregateID: id[:1]}))
	}
	first, err := out.ClaimOutboxByTypes(ctx, "test", []string{"storage"}, 2, 60000)
	require.NoError(t, err)
	require.Len(t, first, 2)
	require.Equal(t, "a", first[0].AggregateID)
	second, err := out.ClaimOutboxByTypes(ctx, "test", []string{"storage"}, 2, 60000)
	require.NoError(t, err)
	require.Len(t, second, 2)
	require.Equal(t, "b", second[0].AggregateID)
	// Later A events cannot overtake its failed head, even after leases release.
	for _, event := range first {
		require.NoError(t, out.MarkOutboxRetry(ctx, event.EventID, 1, time.Now().Add(time.Hour).UnixMilli(), "offline"))
	}
	for _, event := range second {
		require.NoError(t, out.MarkOutboxDone(ctx, event.EventID))
	}
	third, err := out.ClaimOutboxByTypes(ctx, "test", []string{"storage"}, 2, 60000)
	require.NoError(t, err)
	require.Len(t, third, 1)
	require.Equal(t, "b3", third[0].EventID)
	require.NoError(t, out.MarkOutboxDone(ctx, third[0].EventID))
	blocked, err := out.ClaimOutboxByTypes(ctx, "test", []string{"storage"}, 2, 60000)
	require.NoError(t, err)
	require.Empty(t, blocked)
}

func TestStorageBatchDoesNotSkipLockedHead(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	out := repo.NewStorageOutboxRepo(ctx)
	for _, id := range []string{"head", "following"} {
		require.NoError(t, out.EnqueueOutbox(ctx, repo.OutboxEvent{EventID: id, EventType: "storage", AggregateID: "one"}))
	}
	tx := store.UnsDB().Begin()
	require.NoError(t, tx.Error)
	defer tx.Rollback()
	require.NoError(t, tx.Exec("SELECT id FROM uns_collection_storage_outbox WHERE event_id='head' FOR UPDATE").Error)
	claimed, err := out.ClaimOutboxByTypes(ctx, "other", []string{"storage"}, 2, 60000)
	require.NoError(t, err)
	require.Empty(t, claimed)
	require.NoError(t, tx.Rollback().Error)
	claimed, err = out.ClaimOutboxByTypes(ctx, "other", []string{"storage"}, 2, 60000)
	require.NoError(t, err)
	require.Len(t, claimed, 2)
}

func TestCloudOutputBatchThresholdsPreserveMirrorDrain(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	out := repo.NewStorageOutboxRepo(ctx)
	enqueue := func(id, kind string, payload []byte) {
		require.NoError(t, out.EnqueueOutbox(ctx, repo.OutboxEvent{EventID: id, EventType: kind, AggregateID: "target", Payload: payload}))
	}
	claim := func() []repo.OutboxEvent {
		rows, err := out.ClaimOutboxByTypes(ctx, "fixture", []string{repo.ProgramCloudOutputEvent, repo.CollectionStorageEvent}, 16, 120000)
		require.NoError(t, err)
		return rows
	}
	done := func(rows []repo.OutboxEvent) {
		for _, row := range rows {
			require.NoError(t, out.MarkOutboxDone(ctx, row.EventID))
		}
	}
	enqueue("young-cloud", repo.ProgramCloudOutputEvent, []byte(`{}`))
	require.NoError(t, store.UnsDB().Table("uns_collection_storage_outbox").Where("event_id=?", "young-cloud").Update("created_time", time.Now().Add(time.Second)).Error)
	require.Empty(t, claim(), "a young Stream batch waits for the aggregation window")
	require.NoError(t, store.UnsDB().Table("uns_collection_storage_outbox").Where("event_id=?", "young-cloud").Update("created_time", time.Now().Add(-time.Second)).Error)
	rows := claim()
	require.Len(t, rows, 1)
	done(rows)
	for i := 0; i < 16; i++ {
		enqueue(fmt.Sprintf("full-%d", i), repo.ProgramCloudOutputEvent, []byte(`{}`))
	}
	require.NoError(t, out.MarkOutboxRetry(ctx, "full-7", 1, time.Now().Add(time.Hour).UnixMilli(), "offline"))
	require.NoError(t, store.UnsDB().Table("uns_collection_storage_outbox").Where("status='pending'").Update("created_time", time.Now().Add(-time.Second)).Error)
	rows = claim()
	require.Len(t, rows, 7, "the retry blocks later events in the same queue")
	done(rows)
	require.NoError(t, out.MarkOutboxRetry(ctx, "full-7", 1, 0, "offline"))
	rows = claim()
	require.Len(t, rows, 9)
	done(rows)
	for i := 0; i < 3; i++ {
		enqueue(fmt.Sprintf("bytes-%d", i), repo.ProgramCloudOutputEvent, []byte(`{"value":"`+strings.Repeat("a", 256*1024)+`"}`))
	}
	require.NoError(t, store.UnsDB().Table("uns_collection_storage_outbox").Where("event_id=?", "bytes-0").Update("created_time", time.Now().Add(-time.Second)).Error)
	rows = claim()
	require.Len(t, rows, 3)
	done(rows)
	_, saved, err := repo.SaveStorageUploadPolicy(ctx, 0, repo.StorageUploadConfig{Mode: repo.StorageUploadImmediate})
	require.NoError(t, err)
	require.True(t, saved)
	enqueue("fresh-mirror", repo.CollectionStorageEvent, []byte(`{}`))
	rows = claim()
	require.Len(t, rows, 1, "legacy mirror events retain immediate eligibility")
}

func TestStorageUploadCadenceKeepsTheOriginalWindowAndOrder(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	queue := repo.NewStorageOutboxRepo(ctx)
	db := store.UnsDB()
	enqueue := func(id, collection, kind string) {
		t.Helper()
		require.NoError(t, queue.EnqueueOutbox(ctx, repo.OutboxEvent{
			EventID: id, EventType: kind, AggregateType: "collection", AggregateID: collection,
		}))
	}
	claim := func() []repo.OutboxEvent {
		t.Helper()
		rows, err := queue.ClaimOutboxByTypes(ctx, "pmi", []string{repo.CollectionStorageEvent, repo.ProgramCloudOutputEvent}, 16, 120000)
		require.NoError(t, err)
		return rows
	}
	type window struct {
		ReleaseAtMS          int64
		UploadPolicyRevision *int64
		CreatedMS            int64
	}
	windows := func(id string) window {
		t.Helper()
		var row window
		require.NoError(t, db.Table("uns_collection_storage_outbox").Where("event_id=?", id).
			Select("release_at_ms, upload_policy_revision, floor(extract(epoch FROM created_time) * 1000)::bigint AS created_ms").Take(&row).Error)
		return row
	}
	old, err := repo.GetStorageUploadPolicy(ctx)
	require.NoError(t, err)
	require.Zero(t, old.Revision)
	require.Equal(t, repo.StorageUploadPeriodic, old.Mode)
	require.EqualValues(t, 5000, *old.FlushIntervalMS)
	enqueue("legacy", "legacy", repo.CollectionStorageEvent)
	unconfigured := windows("legacy")
	require.Equal(t, (unconfigured.CreatedMS/5000+1)*5000, unconfigured.ReleaseAtMS)
	require.NoError(t, db.Table("uns_collection_storage_outbox").Where("event_id='legacy'").Update("release_at_ms", 0).Error)

	interval := int64(3600000)
	periodic, updated, err := repo.SaveStorageUploadPolicy(ctx, 0, repo.StorageUploadConfig{Mode: repo.StorageUploadPeriodic, FlushIntervalMS: &interval})
	require.NoError(t, err)
	require.True(t, updated)
	require.EqualValues(t, 1, periodic.Revision)
	conflicted, updated, err := repo.SaveStorageUploadPolicy(ctx, 0, old.StorageUploadConfig)
	require.NoError(t, err)
	require.False(t, updated)
	require.Equal(t, periodic.Revision, conflicted.Revision)

	enqueue("scheduled-head", "one", repo.CollectionStorageEvent)
	head := windows("scheduled-head")
	require.Equal(t, (head.CreatedMS/interval+1)*interval, head.ReleaseAtMS)
	require.NotNil(t, head.UploadPolicyRevision)
	require.Equal(t, periodic.Revision, *head.UploadPolicyRevision)
	// Keep this head in the future without depending on proximity to a wall clock boundary.
	require.NoError(t, db.Table("uns_collection_storage_outbox").Where("event_id='scheduled-head'").
		Update("release_at_ms", head.CreatedMS+60000).Error)
	head = windows("scheduled-head")
	enqueue("cloud-independent", "cloud", repo.ProgramCloudOutputEvent)

	current, updated, err := repo.SaveStorageUploadPolicy(ctx, periodic.Revision, repo.StorageUploadConfig{Mode: repo.StorageUploadImmediate})
	require.NoError(t, err)
	require.True(t, updated)
	enqueue("immediate-tail", "one", repo.CollectionStorageEvent)
	require.Zero(t, windows("immediate-tail").ReleaseAtMS)
	require.Equal(t, current.Revision, *windows("immediate-tail").UploadPolicyRevision)
	require.Equal(t, head, windows("scheduled-head"))
	require.Zero(t, windows("cloud-independent").ReleaseAtMS)
	require.Nil(t, windows("cloud-independent").UploadPolicyRevision)
	require.NoError(t, db.Table("uns_collection_storage_outbox").Where("event_id='cloud-independent'").
		Update("created_time", time.Now().Add(-10*time.Second)).Error)

	for _, id := range []string{"cloud-independent", "legacy"} {
		rows := claim()
		require.Len(t, rows, 1)
		require.Equal(t, id, rows[0].EventID)
		require.NoError(t, queue.MarkClaimedOutboxDone(ctx, rows[0]))
	}
	require.Empty(t, claim(), "an unreleased head blocks an immediate follower")
	require.NoError(t, db.Table("uns_collection_storage_outbox").Where("event_id='scheduled-head'").Update("release_at_ms", 0).Error)
	rows := claim()
	require.Len(t, rows, 2)
	require.Equal(t, "scheduled-head", rows[0].EventID)
	require.Equal(t, "immediate-tail", rows[1].EventID)
}

func TestStorageUploadPolicyConcurrentRevisionChange(t *testing.T) {
	testkit.NewTestDB(t)
	ctx := context.Background()
	initial, err := repo.GetStorageUploadPolicy(ctx)
	require.NoError(t, err)
	type result struct {
		policy  repo.StorageUploadPolicy
		updated bool
		err     error
	}
	start := make(chan struct{})
	saves := make(chan result, 2)
	for _, interval := range []int64{30000, 60000} {
		go func(interval int64) {
			<-start
			policy, updated, err := repo.SaveStorageUploadPolicy(ctx, initial.Revision, repo.StorageUploadConfig{
				Mode: repo.StorageUploadPeriodic, FlushIntervalMS: &interval,
			})
			saves <- result{policy, updated, err}
		}(interval)
	}
	close(start)
	first, second := <-saves, <-saves
	require.NoError(t, first.err)
	require.NoError(t, second.err)
	require.NotEqual(t, first.updated, second.updated)
	require.Equal(t, first.policy, second.policy)
	final, err := repo.GetStorageUploadPolicy(ctx)
	require.NoError(t, err)
	require.Equal(t, initial.Revision+1, final.Revision)
	require.Equal(t, first.policy, final)
}

func TestStorageClaimSkipsLockedHeadAndFencesAnExpiredWorker(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	setImmediateStoragePolicy(t, ctx)
	queue := repo.NewStorageOutboxRepo(ctx)
	other := repo.NewStorageOutboxRepo(ctx)
	kinds := []string{repo.CollectionStorageEvent}
	for _, id := range []string{"a1", "a2", "b1"} {
		require.NoError(t, queue.EnqueueOutbox(ctx, repo.OutboxEvent{
			EventID: id, EventType: repo.CollectionStorageEvent, AggregateID: id[:1],
		}))
	}
	tx := store.UnsDB().Begin()
	require.NoError(t, tx.Error)
	defer tx.Rollback()
	var locked int64
	require.NoError(t, tx.Raw("SELECT id FROM uns_collection_storage_outbox WHERE event_id='a1' FOR UPDATE").Scan(&locked).Error)
	rows, err := other.ClaimOutboxByTypes(ctx, "worker", kinds, 16, 120000)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "b1", rows[0].EventID, "another Collection can progress without skipping the first Collection's head")
	require.NoError(t, other.MarkClaimedOutboxDone(ctx, rows[0]))
	require.NoError(t, tx.Commit().Error)

	previous, err := queue.ClaimOutboxByTypes(ctx, "worker", kinds, 1, 120000)
	require.NoError(t, err)
	require.Len(t, previous, 1)
	require.Equal(t, "a1", previous[0].EventID)
	require.NoError(t, store.UnsDB().Table("uns_collection_storage_outbox").Where("event_id='a1'").Update("locked_until_time", 0).Error)
	current, err := other.ClaimOutboxByTypes(ctx, "worker", kinds, 1, 120000)
	require.NoError(t, err)
	require.Len(t, current, 1)
	require.Equal(t, previous[0].EventID, current[0].EventID)
	require.NotEqual(t, previous[0].LockedBy, current[0].LockedBy)
	require.NoError(t, queue.MarkClaimedOutboxBatchDone(ctx, previous))
	stillClaimed, err := queue.GetOutboxEvent(ctx, "a1")
	require.NoError(t, err)
	require.Equal(t, "pending", stillClaimed.Status)
	require.Equal(t, current[0].LockedBy, stillClaimed.LockedBy)

	require.NoError(t, other.MarkClaimedOutboxBatchDone(ctx, current))
	require.NoError(t, queue.MarkClaimedOutboxRetry(ctx, previous[0], 5, time.Now().Add(time.Hour).UnixMilli(), "late result"))
	completed, err := queue.GetOutboxEvent(ctx, "a1")
	require.NoError(t, err)
	require.Equal(t, "done", completed.Status)
	require.Empty(t, completed.LastError)
	rows, err = queue.ClaimOutboxByTypes(ctx, "worker", kinds, 16, 120000)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "a2", rows[0].EventID)
}

func TestStorageBatchDeferredRowsRecoverInOrder(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	setImmediateStoragePolicy(t, ctx)
	queue := repo.NewStorageOutboxRepo(ctx)
	db := store.UnsDB()
	kinds := []string{repo.CollectionStorageEvent, repo.ProgramCloudOutputEvent}
	claim := func(limit int) []repo.OutboxEvent {
		t.Helper()
		rows, err := queue.ClaimOutboxByTypes(ctx, "worker", kinds, limit, 120000)
		require.NoError(t, err)
		return rows
	}
	for _, id := range []string{"head", "legacy-head", "legacy-tail", "new-tail"} {
		require.NoError(t, queue.EnqueueOutbox(ctx, repo.OutboxEvent{
			EventID: id, EventType: repo.CollectionStorageEvent, AggregateID: "one",
		}))
	}
	const headFailure = "CENTER_COMMIT_NOT_CONFIRMED"
	const legacyAttempts = 6
	future := time.Now().Add(time.Hour).UnixMilli()
	require.NoError(t, queue.MarkOutboxRetry(ctx, "head", 1, future, headFailure))
	for _, id := range []string{"legacy-head", "legacy-tail"} {
		require.NoError(t, queue.MarkOutboxRetry(ctx, id, legacyAttempts, future, repo.CollectionStorageWaitingForPriorDelivery))
	}
	require.NoError(t, queue.EnqueueOutbox(ctx, repo.OutboxEvent{
		EventID: "cloud", EventType: repo.ProgramCloudOutputEvent, AggregateID: "two",
	}))
	require.NoError(t, db.Table("uns_collection_storage_outbox").Where("event_id='cloud'").
		Update("created_time", time.Now().Add(-time.Minute)).Error)
	require.NoError(t, queue.MarkOutboxRetry(ctx, "cloud", 1, future, repo.CollectionStorageWaitingForPriorDelivery))
	require.NoError(t, queue.EnqueueOutbox(ctx, repo.OutboxEvent{
		EventID: "lookalike", EventType: repo.CollectionStorageEvent, AggregateID: "three",
	}))
	require.NoError(t, queue.MarkOutboxRetry(ctx, "lookalike", 1, future, repo.CollectionStorageWaitingForPriorDelivery+"_OR_CONNECTION"))
	require.Empty(t, claim(4), "a real failure blocks its Collection and only the exact Collection deferral is exempt")

	require.NoError(t, queue.MarkOutboxRetry(ctx, "head", 1, 0, headFailure))
	tx := db.Begin()
	require.NoError(t, tx.Error)
	defer tx.Rollback()
	var locked int64
	require.NoError(t, tx.Raw("SELECT id FROM uns_collection_storage_outbox WHERE event_id='head' FOR UPDATE").Scan(&locked).Error)
	require.NotZero(t, locked)
	require.Empty(t, claim(4), "a reserved head blocks its Collection")
	require.NoError(t, tx.Rollback().Error)
	head := claim(1)
	require.Len(t, head, 1)
	require.Equal(t, "head", head[0].EventID)
	require.Empty(t, claim(4), "a leased head blocks its Collection")
	require.NoError(t, queue.MarkClaimedOutboxDone(ctx, head[0]))

	headRow := db.Table("uns_collection_storage_outbox").Where("event_id='legacy-head'")
	require.NoError(t, headRow.Update("release_at_ms", future).Error)
	require.Empty(t, claim(4), "a deferral still honors the original release time")
	require.NoError(t, headRow.Update("release_at_ms", 0).Error)

	worker := NewWorker(ctx, WithStore(queue))
	worker.RegisterBatch(repo.CollectionStorageEvent, func(_ context.Context, rows []repo.OutboxEvent) map[string]error {
		require.Len(t, rows, 3)
		require.Equal(t, "legacy-head", rows[0].EventID)
		require.Equal(t, "legacy-tail", rows[1].EventID)
		require.Equal(t, "new-tail", rows[2].EventID)
		return map[string]error{
			"legacy-head": fmt.Errorf("%s", headFailure),
			"legacy-tail": ErrWaitingForPriorDelivery,
			"new-tail":    fmt.Errorf("deferred: %w", ErrWaitingForPriorDelivery),
		}
	})
	count, err := worker.drain(ctx)
	require.NoError(t, err)
	require.Equal(t, 3, count, "legacy deferrals can rejoin the ready prefix after confirmation")
	failed, err := queue.GetOutboxEvent(ctx, "legacy-head")
	require.NoError(t, err)
	require.Equal(t, legacyAttempts+1, failed.Attempts)
	require.Equal(t, headFailure, failed.LastError)
	require.Greater(t, failed.NextRetryTime, time.Now().UnixMilli())
	for id, attempts := range map[string]int{"legacy-tail": legacyAttempts, "new-tail": 0} {
		row, err := queue.GetOutboxEvent(ctx, id)
		require.NoError(t, err)
		require.Equal(t, "pending", row.Status)
		require.Equal(t, attempts, row.Attempts)
		require.Equal(t, repo.CollectionStorageWaitingForPriorDelivery, row.LastError)
		require.LessOrEqual(t, row.NextRetryTime, time.Now().UnixMilli())
		require.Empty(t, row.LockedBy)
		require.Zero(t, row.LockedUntilTime)
	}
	require.Empty(t, claim(4), "the new failure remains the FIFO head")
}

func TestStorageBatchAcknowledgesBeforeRetryAndBatchesDeferrals(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	setImmediateStoragePolicy(t, ctx)
	queue := repo.NewStorageOutboxRepo(ctx)
	db := store.UnsDB()
	ids := []string{"confirmed", "failed", "missing", "deferred-a", "deferred-b"}
	for _, id := range ids {
		require.NoError(t, queue.EnqueueOutbox(ctx, repo.OutboxEvent{
			EventID: id, EventType: repo.CollectionStorageEvent, AggregateID: "one",
		}))
	}
	releaseAt := time.Now().Add(-time.Minute).UnixMilli()
	require.NoError(t, db.Table("uns_collection_storage_outbox").Where("event_id IN ?", ids[3:]).
		Update("release_at_ms", releaseAt).Error)
	require.NoError(t, queue.MarkOutboxRetry(ctx, "deferred-a", 3, 0, "previous failure"))
	require.NoError(t, queue.MarkOutboxRetry(ctx, "deferred-b", 6, 0, "previous failure"))

	// A statement trigger checks that the head was committed before each
	// retry write and that both deferred rows are released in one statement.
	require.NoError(t, db.Exec(`
CREATE TABLE test_outbox_retry_writes (
 id bigint GENERATED ALWAYS AS IDENTITY, event_count integer NOT NULL, acknowledged boolean NOT NULL
);
CREATE FUNCTION record_outbox_retry_write() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 INSERT INTO test_outbox_retry_writes(event_count, acknowledged)
 SELECT count(*), (
  SELECT status='done' AND xmin <> pg_current_xact_id()::xid
  FROM uns_collection_storage_outbox WHERE event_id='confirmed'
 )
 FROM changed_rows WHERE status='pending' AND locked_by='' AND last_error<>''
 HAVING count(*)>0;
 RETURN NULL;
END;
$$;
CREATE TRIGGER test_outbox_retry_write AFTER UPDATE ON uns_collection_storage_outbox
 REFERENCING NEW TABLE AS changed_rows FOR EACH STATEMENT EXECUTE FUNCTION record_outbox_retry_write();
`).Error)
	const failure = "CENTER_COMMIT_NOT_CONFIRMED"
	worker := NewWorker(ctx, WithStore(queue))
	worker.RegisterBatch(repo.CollectionStorageEvent, func(delivery context.Context, rows []repo.OutboxEvent) map[string]error {
		require.Len(t, rows, len(ids))
		for i, row := range rows {
			require.Equal(t, ids[i], row.EventID)
		}
		ConfirmCollectionPage(delivery, rows[:1], false)
		require.Eventually(t, func() bool {
			row, err := queue.GetOutboxEvent(ctx, ids[0])
			return err == nil && row.Status == "done"
		}, 5*time.Second, 10*time.Millisecond, "a confirmed page can finish while the next page is in flight")
		return map[string]error{
			"confirmed":  nil,
			"failed":     fmt.Errorf("%s", failure),
			"deferred-a": ErrWaitingForPriorDelivery,
			"deferred-b": fmt.Errorf("deferred: %w", ErrWaitingForPriorDelivery),
		}
	})
	count, err := worker.drain(ctx)
	require.NoError(t, err)
	require.Equal(t, len(ids), count)

	type retryWrite struct {
		EventCount   int
		Acknowledged bool
	}
	var writes []retryWrite
	require.NoError(t, db.Table("test_outbox_retry_writes").Order("id").Find(&writes).Error)
	require.Equal(t, []retryWrite{{1, true}, {1, true}, {2, true}}, writes)
	head, err := queue.GetOutboxEvent(ctx, "confirmed")
	require.NoError(t, err)
	require.Equal(t, "done", head.Status)
	require.Empty(t, head.LockedBy)
	for id, message := range map[string]string{"failed": failure, "missing": "batch receipt missing"} {
		row, err := queue.GetOutboxEvent(ctx, id)
		require.NoError(t, err)
		require.Equal(t, "pending", row.Status)
		require.Equal(t, 1, row.Attempts)
		require.Equal(t, message, row.LastError)
		require.Greater(t, row.NextRetryTime, time.Now().UnixMilli())
	}
	for id, attempts := range map[string]int{"deferred-a": 3, "deferred-b": 6} {
		row, err := queue.GetOutboxEvent(ctx, id)
		require.NoError(t, err)
		require.Equal(t, "pending", row.Status)
		require.Equal(t, attempts, row.Attempts)
		require.Equal(t, repo.CollectionStorageWaitingForPriorDelivery, row.LastError)
		require.Empty(t, row.LockedBy)
		require.Zero(t, row.LockedUntilTime)
		var persistedReleaseAt int64
		require.NoError(t, db.Table("uns_collection_storage_outbox").Where("event_id = ?", id).
			Pluck("release_at_ms", &persistedReleaseAt).Error)
		require.Equal(t, releaseAt, persistedReleaseAt)
	}
}

func TestStorageBatchDeferralsUseOnlyCurrentCollectionLeases(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	setImmediateStoragePolicy(t, ctx)
	queue := repo.NewStorageOutboxRepo(ctx)
	db := store.UnsDB()
	kinds := []string{repo.CollectionStorageEvent, repo.ProgramCloudOutputEvent}
	for _, id := range []string{"current", "unrelated", "renewed", "expired", "changed-expiry", "cloud"} {
		kind := repo.CollectionStorageEvent
		if id == "cloud" {
			kind = repo.ProgramCloudOutputEvent
		}
		require.NoError(t, queue.EnqueueOutbox(ctx, repo.OutboxEvent{EventID: id, EventType: kind, AggregateID: "one"}))
	}
	claimed, err := queue.ClaimOutboxByTypes(ctx, "worker", kinds, 10, 120000)
	require.NoError(t, err)
	require.Len(t, claimed, 6)
	leases := make(map[string]repo.OutboxEvent, len(claimed))
	for _, event := range claimed {
		leases[event.EventID] = event
	}
	stale := leases["renewed"]
	renewed := stale
	renewed.LockedBy = "new-lease-token"
	require.NoError(t, db.Table("uns_collection_storage_outbox").Where("event_id = ?", renewed.EventID).
		Update("locked_by", renewed.LockedBy).Error)
	expired := leases["expired"]
	expired.LockedUntilTime = time.Now().Add(-time.Second).UnixMilli()
	require.NoError(t, db.Table("uns_collection_storage_outbox").Where("event_id = ?", expired.EventID).
		Update("locked_until_time", expired.LockedUntilTime).Error)
	oldExpiry := leases["changed-expiry"]
	oldExpiry.LockedUntilTime--
	wrongType := leases["cloud"]
	wrongType.EventType = repo.CollectionStorageEvent
	require.NoError(t, queue.MarkClaimedCollectionStorageBatchDeferred(ctx, []repo.OutboxEvent{
		leases["current"], stale, expired, oldExpiry, wrongType,
	}))
	released, err := queue.GetOutboxEvent(ctx, "current")
	require.NoError(t, err)
	require.Equal(t, repo.CollectionStorageWaitingForPriorDelivery, released.LastError)
	require.Empty(t, released.LockedBy)
	for _, lease := range []repo.OutboxEvent{leases["unrelated"], renewed, expired, leases["changed-expiry"], leases["cloud"]} {
		row, err := queue.GetOutboxEvent(ctx, lease.EventID)
		require.NoError(t, err)
		require.Empty(t, row.LastError, lease.EventID)
		require.Equal(t, lease.LockedBy, row.LockedBy, lease.EventID)
		require.Equal(t, lease.LockedUntilTime, row.LockedUntilTime, lease.EventID)
	}
}

func TestCollectionPageAckKeepsTheHeadThroughPartialFailure(t *testing.T) {
	testkit.NewTestDB(t)
	ctx := context.Background()
	setImmediateStoragePolicy(t, ctx)
	queue := repo.NewStorageOutboxRepo(ctx)
	queue.PrefetchCollectionPages("center", 8)
	ids := []string{"head", "first", "second", "failed", "following"}
	for _, id := range ids {
		require.NoError(t, queue.EnqueueOutbox(ctx, repo.OutboxEvent{AggregateID: "target", EventType: repo.CollectionStorageEvent, EventID: id,
			Payload: json.RawMessage(`{"kind":"sample","policy":{"centerId":"center"}}`)}))
	}
	worker := NewWorker(ctx, WithStore(queue), WithBatchSize(2))
	var observed []int
	worker.RegisterBatch(repo.CollectionStorageEvent, func(ctx context.Context, events []repo.OutboxEvent) map[string]error {
		require.Len(t, events, len(ids))
		require.NotZero(t, events[0].HeadLeaseID)
		ObserveCollectionBatchAcknowledged(ctx, func(persisted int) {
			observed = append(observed, persisted)
		})
		ConfirmCollectionPage(ctx, events[:3], false)
		require.Eventually(t, func() bool {
			row, err := queue.GetOutboxEvent(ctx, "second")
			return err == nil && row.Status == "done"
		}, 5*time.Second, 10*time.Millisecond)
		head, err := queue.GetOutboxEvent(ctx, "head")
		require.NoError(t, err)
		require.Equal(t, "pending", head.Status)
		require.NotEmpty(t, head.LockedBy)
		require.Empty(t, observed, "the final durable progress is still pending")
		competing, err := repo.NewStorageOutboxRepo(ctx).ClaimOutboxByTypes(ctx, "other", []string{repo.CollectionStorageEvent}, 5, 60000)
		require.NoError(t, err)
		require.Empty(t, competing)
		return map[string]error{"head": nil, "first": nil, "second": nil,
			"failed": fmt.Errorf("connection lost"), "following": ErrYieldStorageBatch}
	})
	n, err := worker.drain(ctx)
	require.NoError(t, err)
	require.Equal(t, len(ids), n)
	require.Equal(t, []int{3}, observed, "the measurement includes persisted tails and the final head")
	for i, id := range ids {
		row, err := queue.GetOutboxEvent(ctx, id)
		require.NoError(t, err)
		require.Empty(t, row.LockedBy, id)
		if i < 3 {
			require.Equal(t, "done", row.Status, id)
		} else {
			require.Equal(t, "pending", row.Status, id)
		}
		if id == "failed" {
			require.Equal(t, 1, row.Attempts)
		} else {
			require.Zero(t, row.Attempts)
		}
	}
}

func TestCollectionReadAheadHonorsFrozenCenter(t *testing.T) {
	testkit.NewTestDB(t)
	ctx := context.Background()
	setImmediateStoragePolicy(t, ctx)
	store := repo.NewStorageOutboxRepo(ctx)
	store.PrefetchCollectionPages("known-center", 3)
	for _, target := range []string{"a", "b", "c"} {
		center := "known-center"
		if target == "c" {
			center = "other-center"
		}
		for i := range 3 {
			id := fmt.Sprintf("%s-%d", target, i)
			payload, err := json.Marshal(repo.CollectionStorageDelivery{EventID: id, Kind: "sample", Policy: repo.CollectionStoragePolicy{CenterID: center, TargetCollectionID: target}})
			require.NoError(t, err)
			require.NoError(t, store.EnqueueOutbox(ctx, repo.OutboxEvent{EventID: id, EventType: repo.CollectionStorageEvent, AggregateID: target, Payload: payload}))
		}
	}
	for i, target := range []string{"a", "b", "c"} {
		events, err := store.ClaimOutboxByTypes(ctx, "sender", []string{repo.CollectionStorageEvent}, 1, 60000)
		require.NoError(t, err)
		if i < 2 {
			require.Len(t, events, 3)
			require.NotZero(t, events[0].HeadLeaseID)
		} else {
			require.Len(t, events, 1)
			require.Zero(t, events[0].HeadLeaseID)
		}
		require.Equal(t, target, events[0].AggregateID)
		count, err := store.CompleteClaimedOutboxBatch(ctx, events)
		require.NoError(t, err)
		require.EqualValues(t, len(events), count)
	}
}

func TestStorageMemberRejectionSurvivesRestartAndLeaseExpiry(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	setImmediateStoragePolicy(t, ctx)
	queue := repo.NewStorageOutboxRepo(ctx)
	policy := repo.CollectionStoragePolicy{CollectionID: "source", CenterID: "center", TargetCollectionID: "target"}
	push := func(id, kind, recordID string) {
		raw, err := json.Marshal(map[string]any{"eventId": id, "kind": kind, "policy": policy, "value": map[string]string{"recordId": recordID}})
		require.NoError(t, err)
		require.NoError(t, queue.EnqueueOutbox(ctx, repo.OutboxEvent{EventID: id, EventType: repo.CollectionStorageEvent, AggregateID: "one", Payload: raw}))
	}
	push("parent", "create", "r1")
	push("other", "sample", "r2")
	worker := NewWorker(ctx, WithStore(queue))
	worker.RegisterBatch(repo.CollectionStorageEvent, func(context.Context, []repo.OutboxEvent) map[string]error {
		return map[string]error{"parent": repo.CollectionMemberFailure{Status: "rejected", Code: "SCHEMA_MISMATCH", Scope: "record"}, "other": nil}
	})
	count, err := worker.drain(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, count)
	parent, err := queue.GetOutboxEvent(ctx, "parent")
	require.NoError(t, err)
	require.Equal(t, "rejected", parent.Status)
	require.NotEmpty(t, parent.Payload)
	push("child", "sample", "r1")
	push("next", "sample", "r2")
	restarted := repo.NewStorageOutboxRepo(store.UnsDB())
	leased, err := restarted.ClaimOutboxByTypes(ctx, "restart", []string{repo.CollectionStorageEvent}, 16, 60000)
	require.NoError(t, err)
	require.Len(t, leased, 2)
	blocked, err := repo.BlockedCollectionStorageEvents(ctx, policy, leased)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"child": "record"}, blocked)
	stale := leased[0]
	stale.LockedBy = "expired"
	failure := repo.CollectionMemberFailure{Status: "blocked", Code: "DEPENDENCY_REJECTED", Scope: "record"}
	require.NoError(t, restarted.ParkCollectionStorageMembers(ctx, map[repo.CollectionMemberFailure][]repo.OutboxEvent{failure: {stale}}))
	current, err := queue.GetOutboxEvent(ctx, stale.EventID)
	require.NoError(t, err)
	require.Equal(t, "pending", current.Status)
	require.Equal(t, leased[0].LockedBy, current.LockedBy)
	require.NoError(t, restarted.ParkCollectionStorageMembers(ctx, map[repo.CollectionMemberFailure][]repo.OutboxEvent{failure: leased[:1]}))
	require.NoError(t, restarted.MarkClaimedOutboxDone(ctx, leased[1]))
	stillBlocked, err := queue.GetOutboxEvent(ctx, "child")
	require.NoError(t, err)
	require.Equal(t, "blocked", stillBlocked.Status)
	otherPolicy := policy
	otherPolicy.CenterID = "another-center"
	blocked, err = repo.BlockedCollectionStorageEvents(ctx, otherPolicy, leased)
	require.NoError(t, err)
	require.Empty(t, blocked)
}

func TestStorageClaimRecoversFromSlowPrefix(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	setImmediateStoragePolicy(t, ctx)
	queue := repo.NewStorageOutboxRepo(ctx)
	for _, id := range []string{"first", "next"} {
		require.NoError(t, queue.EnqueueOutbox(ctx, repo.OutboxEvent{EventID: id, EventType: repo.CollectionStorageEvent, AggregateID: "one"}))
	}
	require.NoError(t, store.UnsDB().Exec(`
CREATE FUNCTION slow_large_claim() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF (SELECT count(*) FROM changed WHERE locked_by<>'')>1 OR EXISTS (
  SELECT 1 FROM changed WHERE CASE WHEN locked_by LIKE 'ch/%' THEN
   split_part(locked_by,'/',4)::bigint-split_part(locked_by,'/',3)::bigint>=4 ELSE false END
 ) THEN PERFORM pg_sleep(10); END IF;
 RETURN NULL;
END $$;
CREATE TRIGGER slow_large_claim AFTER UPDATE ON uns_collection_storage_outbox
 REFERENCING NEW TABLE AS changed FOR EACH STATEMENT EXECUTE FUNCTION slow_large_claim();`).Error)
	claim := func() ([]repo.OutboxEvent, error) {
		return queue.ClaimOutboxByTypes(ctx, "worker", []string{repo.CollectionStorageEvent}, 2, 120000)
	}
	_, err := claim()
	require.Error(t, err)
	for _, id := range []string{"first", "next"} {
		items, err := claim()
		require.NoError(t, err)
		require.Len(t, items, 1)
		require.Equal(t, id, items[0].EventID)
		require.NoError(t, queue.MarkClaimedOutboxDone(ctx, items[0]))
	}

	queue = repo.NewStorageOutboxRepo(ctx)
	queue.PrefetchCollectionPages("center", 8)
	for i := range 8 {
		id := fmt.Sprintf("negotiated-%d", i)
		require.NoError(t, queue.EnqueueOutbox(ctx, repo.OutboxEvent{EventID: id, EventType: repo.CollectionStorageEvent, AggregateID: "negotiated",
			Payload: json.RawMessage(`{"policy":{"centerId":"center"}}`)}))
	}
	_, err = claim()
	require.Error(t, err)
	for i := range 2 {
		items, err := claim()
		require.NoError(t, err)
		require.Len(t, items, 4, "halve the failed 8-row negotiated window independently of the 2-row ordinary claim")
		require.Equal(t, fmt.Sprintf("negotiated-%d", 4*i), items[0].EventID)
		count, err := queue.CompleteClaimedOutboxBatch(ctx, items)
		require.NoError(t, err)
		require.EqualValues(t, 4, count)
	}
}

// A client can lose the result after PostgreSQL has produced every claimed row.
// The failed reader must leave the head immediately available to another worker.
func TestStorageClaimReadFailureReleasesHead(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	setImmediateStoragePolicy(t, ctx)
	q := repo.NewStorageOutboxRepo(ctx)
	q.PrefetchCollectionPages("center", 8)
	for _, id := range []string{"first", "second"} {
		require.NoError(t, q.EnqueueOutbox(ctx, repo.OutboxEvent{EventID: id, EventType: repo.CollectionStorageEvent, AggregateID: "target",
			Payload: json.RawMessage(`{"policy":{"centerId":"center"}}`)}))
	}
	readError := errors.New("interrupted reading claimed rows")
	callbacks := store.UnsDB().Callback().Row()
	const name = "test:abort_storage_claim_read"
	var discarded int
	require.NoError(t, callbacks.After("gorm:row").Register(name, func(db *gorm.DB) {
		if discarded != 0 || !strings.Contains(db.Statement.SQL.String(), "claimed ORDER BY id") {
			return
		}
		rows, ok := db.Statement.Dest.(*sql.Rows)
		if !ok {
			return
		}
		for rows.Next() {
			discarded++
		}
		_ = rows.Close()
		db.AddError(readError)
	}))
	t.Cleanup(func() { _ = callbacks.Remove(name) })
	claim := func() ([]repo.OutboxEvent, error) {
		return q.ClaimOutboxByTypes(ctx, "reader", []string{repo.CollectionStorageEvent}, 2, 120000)
	}
	received, err := claim()
	require.ErrorIs(t, err, readError)
	require.Empty(t, received)
	require.Equal(t, 2, discarded)
	received, err = claim()
	require.NoError(t, err)
	require.Len(t, received, 2)
	require.Equal(t, "first", received[0].EventID)
}

func setImmediateStoragePolicy(t *testing.T, ctx context.Context) {
	t.Helper()
	_, saved, err := repo.SaveStorageUploadPolicy(ctx, 0, repo.StorageUploadConfig{Mode: repo.StorageUploadImmediate})
	require.NoError(t, err)
	require.True(t, saved)
}
