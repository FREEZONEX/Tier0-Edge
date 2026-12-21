package repo

import (
	"context"
	"database/sql"

	"gorm.io/gorm"
)

// SourcePlanCatalogToken checks live MVCC identities on each input window.
// Include inactive versions too so the check never has to decompress large
// Stream or deployment documents. Health observations leave the token intact.
func (r *SourceStreamRepo) SourcePlanCatalogToken(ctx context.Context) (string, error) {
	var token string
	err := r.db.WithContext(ctx).Raw(`WITH identities AS (
		SELECT kind,id,xmin::text AS version,ctid::text AS tuple
		FROM public.uns_meta WHERE kind IN ('source','stream','source_plan')
		UNION ALL SELECT 'rollout',identity,xmin::text,ctid::text FROM public.uns_stream_rollout_binding WHERE active
		UNION ALL SELECT kind,id,'','' FROM public.uns_meta WHERE kind='source_state'
	)
	SELECT md5(COALESCE(string_agg(kind||':'||id||':'||version||':'||tuple,'|' ORDER BY kind,id),''))
	FROM identities`).Row().Scan(&token)
	return token, err
}

type planSnapshotKey struct{}

// Read the token and all plans under the same PostgreSQL snapshot. A concurrent
// activation or rollback cannot attach plans from a later snapshot to this token.
func (r *SourceStreamRepo) ReadSourcePlanSnapshot(ctx context.Context, load func(context.Context) error) (string, error) {
	var token string
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var err error
		token, err = NewSourceStreamRepo(tx).SourcePlanCatalogToken(ctx)
		if err != nil {
			return err
		}
		return load(WithUnsTransaction(context.WithValue(ctx, planSnapshotKey{}, true), tx))
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	return token, err
}
