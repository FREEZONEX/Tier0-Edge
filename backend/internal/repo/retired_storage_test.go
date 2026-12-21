package repo_test

import (
	"context"
	"testing"

	"backend/internal/testkit"

	"github.com/stretchr/testify/require"
)

// Storage retired during the unpublished 3.0 cycle stays removed after every
// startup; the idempotent base schema must not create it again.
func TestRetiredSyncAndOutboxStorageRemoved(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db := store.UnsDB()
	retired := []string{
		"public.sync_outbox", "public.sync_sample_capture", "public.sync_mapping", "public.sync_receipt",
		"public.sync_cursor", "public.sync_record_state", "public.sync_mount", "public.sync_send_sequence",
		"public.stream_event_outbox", "public.uns_metadata_event_outbox", "public.uns_stream_meta_task_archive",
	}
	for run := 0; run < 2; run++ {
		if run > 0 {
			require.NoError(t, store.Migrate(context.Background()))
		}
		for _, name := range retired {
			var exists bool
			require.NoError(t, db.Raw(`SELECT to_regclass(?) IS NOT NULL`, name).Scan(&exists).Error)
			require.False(t, exists, name)
		}
		var functions int64
		require.NoError(t, db.Raw(`SELECT count(*) FROM pg_proc p JOIN pg_namespace n ON n.oid=p.pronamespace
			WHERE n.nspname='public' AND p.proname='sync_capture_sample'`).Scan(&functions).Error)
		require.Zero(t, functions)
		var stale bool
		require.NoError(t, db.Raw(`SELECT prosrc ~ '(stream_event_outbox|uns_metadata_event_outbox)' FROM pg_proc
			WHERE oid='public.protect_stream_runtime_storage'::regproc`).Scan(&stale).Error)
		require.False(t, stale)
	}
	// The live receipt table no longer carries the dropped outbox reference.
	var references int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM pg_constraint WHERE contype='f' AND confrelid='public.stream_receipt'::regclass`).Scan(&references).Error)
	require.Zero(t, references)
}
