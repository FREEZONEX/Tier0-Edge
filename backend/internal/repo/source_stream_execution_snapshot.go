package repo

import (
	"context"
	"strings"

	"gorm.io/gorm"
)

// ProgramExecutionSnapshot reads live admission/Stream state and the frozen
// version on one statement snapshot. It is never cached across host calls.
type ProgramExecutionSnapshot struct {
	Run     StreamRun     `gorm:"embedded;embeddedPrefix:run_"`
	Stream  Stream        `gorm:"embedded;embeddedPrefix:stream_"`
	Version StreamVersion `gorm:"embedded;embeddedPrefix:version_"`
}

var programExecutionRunColumns = func() string {
	var columns []string
	for _, field := range strings.Fields("id source_id stream_id version_id entry_id model status message_id input_received_at input_resource_ref rollout_binding_identity summary duration_ms created_at") {
		columns = append(columns, "execution_run."+field+" AS run_"+field)
	}
	columns = append(columns, `COALESCE(execution_run.finished_at,execution_run.updated_at) AS run_diagnostic_at`,
		`public.stream_diagnostic_error_code(CASE WHEN execution_run.status='result-unknown' THEN 'unknown' ELSE execution_run.status END,execution_run.summary) AS run_diagnostic_code`)
	return strings.Join(columns, ",")
}()

const programExecutionVersionColumns = `execution_run.version_id AS version_id,execution_run.stream_id AS version_stream_id,
	COALESCE((execution_version.data->>'sourceRevision')::bigint,0) AS version_source_revision,
	COALESCE(execution_version.data->'sourceManifest','[]'::jsonb) AS version_source_manifest,
	COALESCE(execution_version.data->'programManifest','{}'::jsonb) AS version_program_manifest,
	COALESCE((execution_version.data->>'activatedAt')::bigint,0) AS version_activated_at,
	execution_version.data->'document' AS version_document,execution_version.created_at AS version_created_at`

var programExecutionColumns = func() string {
	columns := []string{programExecutionRunColumns}
	// Equality to the Run's canonical positive IDs supplies the identities
	// without casting unrelated modern metadata IDs through numeric views.
	columns = append(columns, `execution_run.stream_id AS stream_id,NULL::bigint AS stream_source_id,
		execution_stream.data->>'name' AS stream_name,execution_stream.data->>'model' AS stream_model,
		execution_stream.data->'document' AS stream_document,
		COALESCE(execution_stream.data->'draftManifest','{}'::jsonb) AS stream_draft_manifest,
		execution_stream.revision AS stream_revision,
		COALESCE((execution_stream.data->>'activeVersion')::bigint,0) AS stream_active_version,
		COALESCE((execution_stream.data->>'pendingVersion')::bigint,0) AS stream_pending_version,
		execution_stream.data->>'status' AS stream_status,
		execution_stream.created_at AS stream_created_at,execution_stream.updated_at AS stream_updated_at,
		execution_stream.deleted_at AS stream_deleted_at`)
	columns = append(columns, programExecutionVersionColumns)
	return strings.Join(columns, ",")
}()

func (r *SourceStreamRepo) ProgramExecutionSnapshot(ctx context.Context, runID string) (ProgramExecutionSnapshot, error) {
	var snapshot ProgramExecutionSnapshot
	if runID == "" || len(runID) > 64 {
		return snapshot, ErrInvalidArgument
	}
	err := r.programExecutionSnapshotQuery(ctx, runID, true).Take(&snapshot).Error
	return snapshot, err
}

func (r *SourceStreamRepo) programExecutionSnapshotQuery(ctx context.Context, runID string, live bool) *gorm.DB {
	query := r.db.WithContext(ctx).Table("public.uns_stream_run AS execution_run").
		Select(programExecutionColumns).
		Joins(`JOIN public.uns_meta AS execution_stream ON execution_stream.kind='stream'
			AND execution_stream.id=execution_run.stream_id::text
			AND execution_stream.data->>'model'<>'script'`).
		Joins(`JOIN public.uns_meta AS execution_version ON execution_version.kind='source_plan'
			AND execution_version.id=execution_run.version_id::text
			AND execution_version.data->>'streamId'=execution_run.stream_id::text
			AND jsonb_exists(execution_version.data,'programManifest')`).
		Where("execution_run.id=? AND execution_run.stream_id>0 AND execution_run.version_id>0", runID)
	if live {
		query = query.Where("execution_stream.deleted_at=0")
	}
	return query
}
