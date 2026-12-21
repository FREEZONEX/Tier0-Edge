package edgesql

// 使用独立真实 PostgreSQL 检查实际语法/对象错误、只读限制与结果大小边界。
import (
	"context"
	"github.com/jackc/pgx/v5/pgconn"
	"testing"

	"backend/internal/testkit"
	"github.com/stretchr/testify/require"
)

func TestSQLSafeErrorsPostgres(t *testing.T) {
	store, _ := testkit.NewTestDB(t)
	db, err := store.UnsDB().DB()
	require.NoError(t, err)
	for _, tc := range []struct{ sql, code string }{
		{"select broken syntax ???", SQLInvalidCode},
		{"select missing_column from pg_catalog.pg_class limit 1", SQLObjectNotFoundCode},
		{"create table forbidden_sql_test(id integer)", SQLInvalidCode},
		{"select repeat('x',1048577) as payload", "SOURCE_RESOURCE_LIMIT"},
	} {
		_, _, _, err := ReadNamed(context.Background(), db, tc.sql, 1, "postgres")
		require.Error(t, err)
		wrapped := SafeError(context.Background(), err)
		require.Equal(t, tc.code, DiagnosticCode(wrapped))
		var native interface{ SourceError() (string, string) }
		require.ErrorAs(t, wrapped, &native)
		code, message := native.SourceError()
		require.Contains(t, message, err.Error())
		if tc.code != "SOURCE_RESOURCE_LIMIT" {
			var original *pgconn.PgError
			require.ErrorAs(t, wrapped, &original)
			require.Equal(t, original.Code, code)
		}
	}
	_, err = db.ExecContext(context.Background(), "DO $$ BEGIN RAISE EXCEPTION 'native failure' USING ERRCODE='P9001', DETAIL='row 42', HINT='inspect orders'; END $$")
	require.Error(t, err)
	var native interface{ SourceError() (string, string) }
	require.ErrorAs(t, SafeError(context.Background(), err), &native)
	code, message := native.SourceError()
	require.Equal(t, "P9001", code)
	require.Contains(t, message, "DETAIL: row 42")
	require.Contains(t, message, "HINT: inspect orders")
	items, _, truncated, err := ReadNamed(context.Background(), db, "select generate_series(1,3) as n", 1, "postgres")
	require.NoError(t, err)
	require.True(t, truncated)
	require.Len(t, items, 1)
}
