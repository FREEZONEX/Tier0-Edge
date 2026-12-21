package repo_test

// 独立PG验证前向迁移保留既有回执、消费回执摘要/事务约束与公开元数据隔离。
import (
	"context"
	"strings"
	"testing"

	"backend/internal/repo"
	"backend/internal/testkit"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestProgramSourceReceiptMigrationAndIsolation(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db, ctx := store.UnsDB(), context.Background()
	digest := strings.Repeat("a", 64)
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		_, err := repo.ReserveProgramMetadataCommit(tx, "old-output", digest)
		return err
	}))
	// Reconstruct only the old constraint in this disposable test database,
	// then let the real forward migrator apply the new ledger entry again.
	require.NoError(t, db.Exec(`ALTER TABLE public.uns_stream_commit_receipt DROP CONSTRAINT uns_stream_commit_receipt_data_check;
 DROP INDEX public.idx_stream_source_receipt_observation;
 ALTER TABLE public.uns_stream_commit_receipt ADD CONSTRAINT uns_stream_commit_receipt_data_check CHECK (
 data ?& ARRAY['type','payload'] AND data->>'type' IS NOT NULL AND jsonb_typeof(data)='object'
 AND data->>'type' IN ('ingestReceipt','programMetadataCommit','programCheckpointCommit')
 AND jsonb_typeof(data->'payload')='object' AND (data->'payload') ? 'digest'
 AND data->'payload'->>'digest' IS NOT NULL AND data->'payload'->>'digest' ~ '^[0-9a-f]{64}$');
 CREATE OR REPLACE FUNCTION public.reject_legacy_stream_meta_task() RETURNS trigger
 LANGUAGE plpgsql SET search_path=pg_catalog AS $old_fence$
 BEGIN
  IF NEW.kind='task' AND NEW.data->>'type' IN
   ('programCheckpoint','ingestReceipt','programMetadataCommit','programCheckpointCommit','metadataEventOutbox') THEN
   RAISE EXCEPTION 'private Stream runtime storage requires the updated Backend' USING ERRCODE='55000';
  END IF;
  RETURN NEW;
 END $old_fence$;
 DELETE FROM public.sys_schema_migration WHERE scope='sink' AND version='3.0.0' AND sequence IN(55,56)`).Error)
	require.NoError(t, store.Migrate(ctx))
	committed, err := repo.ProgramMetadataCommitted(ctx, "old-output", digest)
	require.NoError(t, err)
	require.True(t, committed)
	details := repo.ProgramSourceCommitDetails{StreamID: 1, VersionID: 1, EntryID: "telemetry"}
	_, err = repo.ReserveProgramSourceCommit(db, "new-input", digest, details)
	require.ErrorIs(t, err, repo.ErrInvalidArgument, "receipt reservation requires a business transaction")
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		created, err := repo.ReserveProgramSourceCommit(tx, "new-input", digest, details)
		require.NoError(t, err)
		require.True(t, created)
		return nil
	}))
	var compact, oldIdentity bool
	require.NoError(t, db.Raw(`SELECT NOT jsonb_exists(data,'identity') FROM public.uns_stream_commit_receipt WHERE id='programSourceCommit:new-input'`).Scan(&compact).Error)
	require.True(t, compact)
	require.NoError(t, db.Raw(`SELECT data->>'identity'=id FROM public.uns_stream_commit_receipt WHERE id='programMetadataCommit:old-output'`).Scan(&oldIdentity).Error)
	require.True(t, oldIdentity)
	committed, err = repo.ProgramSourceCommitted(ctx, "new-input", digest)
	require.NoError(t, err)
	require.True(t, committed)
	_, err = repo.ProgramSourceCommitted(ctx, "new-input", strings.Repeat("b", 64))
	require.ErrorIs(t, err, repo.ErrConflict)
	require.ErrorContains(t, db.Exec(`INSERT INTO public.uns_meta(kind,id,data,revision,created_at,updated_at)
 VALUES('task','source-shadow','{"type":"programSourceCommit","payload":{}}'::jsonb,1,1,1)`).Error, "private Stream runtime storage")
	for _, payload := range []string{`{}`, `{"digest":null}`, `{"digest":"short"}`} {
		require.Error(t, db.Exec(`INSERT INTO public.uns_stream_commit_receipt(id,data,revision,created_at,updated_at)
 VALUES('bad-source',jsonb_build_object('type','programSourceCommit','payload',?::jsonb),1,1,1)`, payload).Error)
	}
	require.NoError(t, store.Migrate(ctx), "the already-applied migration remains idempotent through its ledger")
}
