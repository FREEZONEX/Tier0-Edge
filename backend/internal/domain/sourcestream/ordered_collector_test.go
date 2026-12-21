package sourcestream

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"backend/internal/domain/unsmeta"
	"backend/internal/repo"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestOrderedCollectorTransactions(t *testing.T) {
	for _, abort := range []bool{false, true} {
		t.Run(fmt.Sprintf("predecessor_failure_%t", abort), func(t *testing.T) {
			f := newSourceEventFixture(t, `await target.write({mode:"upsert",recordId:ctx.input.id,
     record:{value:ctx.input.value},sample:{value:ctx.input.value},time:ctx.input.time});`)
			ctx, cancel := context.WithTimeout(f.ctx, 15*time.Second)
			defer cancel()
			makeWindow := func(seq int, ids ...string) func(context.Context) bool {
				raws := make([]RawInput, len(ids))
				for i, id := range ids {
					r := f.raw
					r.MessageID = fmt.Sprintf("ordered-%d-%s", seq, id)
					r.Input.Data = map[string]any{"id": id, "value": seq, "time": r.Input.ReceivedAt + int64(seq)}
					raws[i] = r
				}
				run := f.service.PrepareRawSampleWindow(ctx, raws, f.sink)
				require.NotNil(t, run)
				return run
			}
			first := makeWindow(1, "test-blocker", "shared")
			next := makeWindow(2, "next-only", "shared")
			db := f.store.UnsDB()
			const lockID = 884541
			trigger := `CREATE FUNCTION pause_collector() RETURNS trigger LANGUAGE plpgsql AS $$
    BEGIN IF NEW.id='test-blocker' THEN PERFORM pg_advisory_xact_lock(884541); `
			if abort {
				trigger += "RAISE EXCEPTION 'rejected first window'; "
			}
			require.NoError(t, db.Exec(trigger+`END IF; RETURN NEW; END $$;
    CREATE TRIGGER pause_collector BEFORE INSERT ON public.uns_record FOR EACH ROW EXECUTE FUNCTION pause_collector()`).Error)
			hold := db.Begin()
			require.NoError(t, hold.Error)
			defer hold.Rollback()
			require.NoError(t, hold.Exec("SELECT pg_advisory_xact_lock(?)", lockID).Error)
			type laterContext struct{}
			reachedStream := make(chan struct{}, 1)
			require.NoError(t, db.Callback().Query().After("gorm:query").Register("test:shared_stream_fence", func(tx *gorm.DB) {
				if tx.Statement.Context.Value(laterContext{}) == true && strings.Contains(tx.Statement.SQL.String(), "program_stream_projection") && strings.Contains(tx.Statement.SQL.String(), "FOR SHARE") {
					select {
					case reachedStream <- struct{}{}:
					default:
					}
				}
			}))
			firstCtx, orderA := unsmeta.OrderSourceSampleWindow(ctx, nil)
			nextCtx, orderB := unsmeta.OrderSourceSampleWindow(context.WithValue(ctx, laterContext{}, true), orderA)
			a, b := make(chan bool, 1), make(chan bool, 1)
			go func() { a <- orderA.Finish(firstCtx, first(firstCtx)) }()
			go func() { b <- orderB.Finish(nextCtx, next(nextCtx)) }()
			select {
			case <-reachedStream:
			case <-ctx.Done():
				t.Fatal("second transaction did not acquire its shared Stream fence")
			}
			require.Zero(t, sourceEventCount(t, f, "public.uns_stream_commit_receipt"))
			require.Zero(t, sourceEventCount(t, f, "public.uns_record"))
			require.NoError(t, hold.Commit().Error)
			require.Equal(t, !abort, <-a)
			require.Equal(t, !abort, <-b)
			if abort {
				require.Zero(t, sourceEventCount(t, f, "public.uns_stream_commit_receipt"))
				require.Zero(t, sourceEventCount(t, f, "public.uns_sample"))
				require.Zero(t, sourceEventCount(t, f, "public.uns_record"))
				return
			}
			require.EqualValues(t, 4, sourceEventCount(t, f, "public.uns_sample"))
			require.EqualValues(t, 4, sourceEventCount(t, f, "public.uns_stream_commit_receipt"))
			point, err := repo.NewUnsMetaRepo(ctx).Record(ctx, f.collection, "shared")
			require.NoError(t, err)
			require.EqualValues(t, 2, point.Revision)
			require.JSONEq(t, `{"value":2}`, string(point.Data))
		})
	}
}
