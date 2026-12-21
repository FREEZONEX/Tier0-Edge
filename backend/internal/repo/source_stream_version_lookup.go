package repo

import (
	"context"
	"encoding/json"

	"gorm.io/gorm"
)

type standaloneProgramVersionRow struct {
	StreamVersion   `gorm:"embedded"`
	ParentDocument  json.RawMessage `gorm:"column:parent_document"`
	ParentDeletedAt int64           `gorm:"column:parent_deleted_at"`
}

const standaloneProgramVersionColumns = `deployment.id::bigint AS id, (deployment.data->>'streamId')::bigint AS stream_id,
` + standaloneProgramVersionPayloadColumns

const standaloneProgramVersionPayloadColumns = `COALESCE((deployment.data->>'sourceRevision')::bigint,0) AS source_revision,
	COALESCE(deployment.data->'sourceManifest','[]'::jsonb) AS source_manifest,
	COALESCE(deployment.data->'programManifest','{}'::jsonb) AS program_manifest,
	COALESCE((deployment.data->>'activatedAt')::bigint,0) AS activated_at,
	deployment.data->'document' AS document, deployment.created_at,
	stream_parent.data AS parent_document, stream_parent.deleted_at AS parent_deleted_at`

func (row standaloneProgramVersionRow) version() (StreamVersion, error) {
	if err := validateProgramParentDocument(row.ParentDocument); err != nil {
		return StreamVersion{}, err
	}
	return row.StreamVersion, nil
}

// Versioned programs store their parent and immutable version as standalone
// metadata. Read them together instead of expanding every Source's JSON history
// first. Legacy embedded histories continue through the existing fallback.
func (r *SourceStreamRepo) standaloneProgramVersion(ctx context.Context, streamID, id int64) (StreamVersion, error) {
	if streamID <= 0 || id <= 0 {
		return StreamVersion{}, gorm.ErrRecordNotFound
	}
	var row standaloneProgramVersionRow
	err := r.db.WithContext(ctx).Table("public.uns_meta AS stream_parent").
		Select(standaloneProgramVersionColumns).
		// Keep both identities in their native text form in the predicates.
		// Filtering the numeric projection otherwise converts every version
		// of this metadata kind before finding this immutable deployment.
		Joins("JOIN public.uns_meta AS deployment ON deployment.kind='source_plan' AND deployment.id=? AND deployment.data->>'streamId'=? AND jsonb_exists(deployment.data,'programManifest')", sourceKey(id), sourceKey(streamID)).
		Where("stream_parent.kind='stream' AND stream_parent.id=? AND stream_parent.data->>'model'<>'script'", sourceKey(streamID)).Take(&row).Error
	if err != nil {
		return row.StreamVersion, err
	}
	// Preserve the parent-document validation performed by the history reader.
	return row.version()
}

func (r *SourceStreamRepo) standaloneProgramVersions(ctx context.Context, versionKeys [][]any) ([]standaloneProgramVersionRow, error) {
	var versions []standaloneProgramVersionRow
	err := r.db.WithContext(ctx).Table("public.uns_meta AS stream_parent").Select(standaloneProgramVersionColumns).
		Joins("JOIN public.uns_meta AS deployment ON deployment.kind='source_plan' AND deployment.data->>'streamId'=stream_parent.id AND jsonb_exists(deployment.data,'programManifest')").
		Where("stream_parent.kind='stream' AND stream_parent.data->>'model'<>'script' AND (deployment.id,stream_parent.id) IN ?", versionKeys).
		Order("stream_id").Find(&versions).Error
	return versions, err
}

type ProgramReleaseTarget struct {
	StreamID  int64 `json:"streamId"`
	VersionID int64 `json:"versionId"`
}

func (r *SourceStreamRepo) ProgramReleaseNumbers(ctx context.Context, targets []ProgramReleaseTarget) (map[ProgramReleaseTarget]int64, error) {
	result := make(map[ProgramReleaseTarget]int64, len(targets))
	if len(targets) == 0 {
		return result, nil
	}
	if len(targets) > 200 {
		return nil, ErrInvalidArgument
	}
	for _, target := range targets {
		if target.StreamID <= 0 || target.VersionID <= 0 {
			return nil, ErrInvalidArgument
		}
	}
	payload, err := json.Marshal(targets)
	if err != nil {
		return nil, err
	}
	var rows []struct {
		StreamID  int64
		VersionID int64
		Release   int64
		Present   bool
	}
	err = r.db.WithContext(ctx).Raw(`WITH targets AS MATERIALIZED (
	 SELECT DISTINCT "streamId" AS stream_id,"versionId" AS version_id
	 FROM jsonb_to_recordset(?::jsonb) AS t("streamId" bigint,"versionId" bigint)
	), versions AS MATERIALIZED (
	 SELECT id,stream_id FROM public.program_version_projection WHERE stream_id IN (SELECT stream_id FROM targets)
	) SELECT t.stream_id,t.version_id,count(v.id) FILTER (WHERE v.id<=t.version_id) AS release,
	 COALESCE(bool_or(v.id=t.version_id),false) AS present FROM targets t LEFT JOIN versions v ON v.stream_id=t.stream_id
	 GROUP BY t.stream_id,t.version_id`, string(payload)).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if row.Present {
			result[ProgramReleaseTarget{StreamID: row.StreamID, VersionID: row.VersionID}] = row.Release
		}
	}
	return result, nil
}

type ProgramSourceInput struct {
	StreamID    int64
	VersionID   int64
	RunID       string
	Fingerprint string
}

type ProgramSourcePreparation struct {
	Execution StreamExecution
	Committed bool
	Admitted  bool
	Err       error
}

// PrepareProgramSourceInputs reads the frozen releases and replay state once
// per RAW. The later guarded write revalidates every decision under locks.
func (r *SourceStreamRepo) PrepareProgramSourceInputs(ctx context.Context, inputs []ProgramSourceInput) (map[string]ProgramSourcePreparation, error) {
	if len(inputs) < 2 || len(inputs) > MaxProgramSourceSampleBatch {
		return nil, ErrInvalidArgument
	}
	const receiptType = "programSourceCommit"
	runIDs := make([]string, 0, len(inputs))
	receiptIDs := make([]string, 0, len(inputs))
	for _, input := range inputs {
		if !validSourceCommitIdentity(input.RunID, input.Fingerprint) {
			return nil, ErrInvalidArgument
		}
		runIDs = append(runIDs, input.RunID)
		receiptIDs = append(receiptIDs, runtimeTaskID(receiptType, input.RunID))
	}
	var admitted []string
	if err := r.db.WithContext(ctx).Model(&StreamRun{}).Where("id IN ?", runIDs).Pluck("id", &admitted).Error; err != nil {
		return nil, err
	}
	var receipts []integrationTaskRecord
	// Resolve the exact receipt IDs before inspecting the JSON type. The
	// observation index is ordered by Stream/version, so filtering by type
	// during lookup can make PostgreSQL scan it for missing receipt IDs.
	if err := r.db.WithContext(ctx).Raw(`
		WITH candidates AS MATERIALIZED (
			SELECT id, data FROM public.uns_stream_commit_receipt WHERE id IN ?
		)
		SELECT id, data FROM candidates WHERE data->>'type' = ?`, receiptIDs, receiptType).Scan(&receipts).Error; err != nil {
		return nil, err
	}
	byReceipt := make(map[string]integrationTaskRecord, len(receipts))
	for _, receipt := range receipts {
		byReceipt[receipt.ID] = receipt
	}
	admittedSet := make(map[string]bool, len(admitted))
	for _, id := range admitted {
		admittedSet[id] = true
	}
	prepared := make(map[string]ProgramSourcePreparation, len(inputs))
	versionKeys := make([][]any, 0, len(inputs))
	versionSet := make(map[[2]int64]bool, len(inputs))
	for _, input := range inputs {
		id := runtimeTaskID(receiptType, input.RunID)
		if receipt, ok := byReceipt[id]; ok {
			var payload programSourceReceiptPayload
			err := decodeIntegrationTask(receipt, receiptType, input.RunID, &payload)
			if err == nil && payload.Digest != input.Fingerprint {
				err = ErrConflict
			}
			prepared[input.RunID] = ProgramSourcePreparation{Committed: err == nil, Err: err}
		} else {
			key := [2]int64{input.StreamID, input.VersionID}
			if !versionSet[key] {
				versionKeys = append(versionKeys, []any{sourceKey(input.VersionID), sourceKey(input.StreamID)})
				versionSet[key] = true
			}
		}
	}
	if len(versionKeys) == 0 {
		return prepared, nil
	}
	versions, err := r.standaloneProgramVersions(ctx, versionKeys)
	if err != nil {
		return nil, err
	}
	executions := make(map[[2]int64]StreamExecution, len(versions))
	loadedSources := make(map[int64]Source)
	for _, row := range versions {
		var parent streamConfig
		if json.Unmarshal(row.ParentDocument, &parent) != nil || parent.DeletedAt != 0 || row.ParentDeletedAt != 0 || parent.Model != "program" {
			continue
		}
		stream, err := projectStream(0, sourceKey(row.StreamID), parent)
		if err != nil || stream.Status != "enabled" || row.ActivatedAt <= 0 {
			continue
		}
		if _, err := programVersionSources(row.StreamVersion, func(id int64) (Source, error) {
			if source, ok := loadedSources[id]; ok {
				return source, nil
			}
			source, err := r.Source(ctx, id)
			if err == nil {
				loadedSources[id] = source
			}
			return source, err
		}); err != nil {
			continue // Preserve the individual path's disposition for stale inputs.
		}
		executions[[2]int64{row.StreamID, row.ID}] = StreamExecution{Stream: stream, Version: row.StreamVersion}
	}
	for _, input := range inputs {
		if _, resolved := prepared[input.RunID]; resolved {
			continue // A sibling's new input must not overwrite a replay/conflict receipt.
		}
		if execution, ok := executions[[2]int64{input.StreamID, input.VersionID}]; ok {
			prepared[input.RunID] = ProgramSourcePreparation{Execution: execution, Admitted: admittedSet[input.RunID]}
		}
	}
	return prepared, nil
}
