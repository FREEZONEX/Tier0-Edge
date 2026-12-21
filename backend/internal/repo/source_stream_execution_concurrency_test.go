package repo_test

// 真实 PG 验证：共享 Source 的独立 Stream 可并行准入；Source 修改仍被锁定。
import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"testing"
	"time"

	"backend/internal/repo"
	"backend/internal/streamexec"
	"backend/internal/testkit"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestProgramV2SharedSourceExecutionKeepsMutationFence(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	ctx := context.Background()
	r := repo.NewSourceStreamRepo(store)
	source, err := r.CreateSource(ctx, repo.Source{Name: "shared-source", Protocol: "mqtt", Document: `{}`})
	require.NoError(t, err)
	source, err = r.ChangeSource(ctx, source.ID, source.Revision, func(_ *gorm.DB, s *repo.Source) error {
		s.DesiredState, s.Health = "enabled", "healthy"
		return nil
	})
	require.NoError(t, err)
	id := strconv.FormatInt(source.ID, 10)
	manifest := v2RequestManifest()
	manifest.Sources = []streamexec.ProgramSource{{ID: id, Resources: []string{"command"}}}
	var runs []repo.StreamRun
	for i := 0; i < 2; i++ {
		doc := `{"script":"shared"}`
		stream, err := r.SaveProgramV2(ctx, repo.Stream{Name: fmt.Sprintf("shared-%d", i), Model: "program", Document: doc}, 0, manifest)
		require.NoError(t, err)
		stream, version, err := r.StageProgramV2(ctx, stream.ID, stream.Revision, 0, doc, manifest, []repo.StreamSourceSnapshot{{Alias: id, SourceID: source.ID, ConfigRevision: source.ConfigRevision, Resources: []string{"command"}}})
		require.NoError(t, err)
		stream, err = r.ActivateStagedProgramV2(ctx, stream.ID, stream.Revision, version.ID)
		require.NoError(t, err)
		runs = append(runs, repo.StreamRun{ID: fmt.Sprintf("shared-run-%d", i), StreamID: stream.ID, VersionID: version.ID, EntryID: "request", Model: "program", Status: "processing", Summary: `{"requestHash":"shared"}`})
	}
	// Hold the first transaction after it has acquired Source and Stream locks.
	require.NoError(t, store.UnsDB().Exec(`CREATE FUNCTION block_shared_run() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
	 IF NEW.id='shared-run-0' THEN PERFORM pg_advisory_xact_lock(21406317); END IF; RETURN NEW; END $$;
	 CREATE TRIGGER block_shared_run BEFORE INSERT ON public.uns_stream_run FOR EACH ROW EXECUTE FUNCTION block_shared_run()`).Error)
	db, err := store.UnsDB().DB()
	require.NoError(t, err)
	connection, err := db.Conn(ctx)
	require.NoError(t, err)
	defer connection.Close()
	_, err = connection.ExecContext(ctx, "SELECT pg_advisory_lock(21406317)")
	require.NoError(t, err)
	first := make(chan error, 1)
	go func() {
		_, err := r.AdmitProgramV2Run(ctx, runs[0], true)
		first <- err
	}()
	defer func() {
		_, err := connection.ExecContext(ctx, "SELECT pg_advisory_unlock(21406317)")
		require.NoError(t, err)
		select {
		case err := <-first:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Error("blocked admission did not finish after releasing its test lock")
		}
	}()
	require.Eventually(t, func() bool {
		var waiting int64
		err := store.UnsDB().Raw(`SELECT count(*) FROM pg_locks WHERE locktype='advisory' AND objid=21406317 AND NOT granted AND database=(SELECT oid FROM pg_database WHERE datname=current_database())`).Scan(&waiting).Error
		return err == nil && waiting == 1
	}, 5*time.Second, 10*time.Millisecond)
	secondCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	created, err := r.AdmitProgramV2Run(secondCtx, runs[1], true)
	require.NoError(t, err, "independent Stream must not wait for the other admission's Source read lock")
	require.True(t, created)
	var ignored int
	err = store.UnsDB().Raw(`SELECT 1 FROM public.source_projection WHERE id=? FOR UPDATE NOWAIT`, source.ID).Scan(&ignored).Error
	var locked *pgconn.PgError
	require.True(t, errors.As(err, &locked))
	require.Equal(t, "55P03", locked.Code, "Source mutation must still conflict with execution")
}
