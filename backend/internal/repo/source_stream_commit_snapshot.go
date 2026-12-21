package repo

import (
	"context"
	"encoding/json"
	"errors"

	"gorm.io/gorm"
)

// ProgramCommitSnapshot is frozen output context, not live execution authority.
// Historical Stream/version metadata may be soft deleted; the business commit
// still performs its current fences unless an existing receipt already matches.
type ProgramCommitSnapshot struct {
	Run             StreamRun       `gorm:"embedded;embeddedPrefix:run_"`
	Version         StreamVersion   `gorm:"embedded;embeddedPrefix:version_"`
	Owned           bool            `gorm:"column:owned"`
	LineageDocument string          `gorm:"column:lineage_document"`
	ParentDocument  json.RawMessage `gorm:"column:parent_document"`
}

func (r *SourceStreamRepo) ProgramCommitSnapshot(ctx context.Context, runID string, streamID, versionID int64) (ProgramCommitSnapshot, error) {
	var snapshot ProgramCommitSnapshot
	if runID == "" || len(runID) > 64 || streamID <= 0 || versionID <= 0 {
		return snapshot, ErrInvalidArgument
	}
	err := r.programExecutionSnapshotQuery(ctx, runID, false).
		Select(programExecutionRunColumns+","+programExecutionVersionColumns+`,execution_stream.data AS parent_document,
			binding.run_id IS NOT NULL AS owned,binding.lineage AS lineage_document`).
		Joins(`LEFT JOIN public.uns_stream_run_owner AS binding ON binding.run_id=execution_run.id`).
		Where("execution_run.stream_id=? AND execution_run.version_id=?", streamID, versionID).Take(&snapshot).Error
	if err == nil {
		// Version() validates the parent document before returning a standalone
		// version. Preserve that check in this combined read as well.
		var parent streamConfig
		if err := json.Unmarshal(snapshot.ParentDocument, &parent); err != nil {
			return ProgramCommitSnapshot{}, err
		}
		return snapshot, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return snapshot, err
	}
	// Preserve Version's legacy embedded-history fallback. It is not the hot
	// standalone-program path and does not acquire execution authority.
	snapshot.Version, err = r.Version(ctx, streamID, versionID)
	if err != nil {
		return ProgramCommitSnapshot{}, err
	}
	snapshot.Run, err = r.Run(ctx, runID)
	if err != nil {
		return ProgramCommitSnapshot{}, err
	}
	if snapshot.Run.StreamID != streamID || snapshot.Run.VersionID != versionID {
		return ProgramCommitSnapshot{}, ErrConflict
	}
	var binding programRunOwner
	q := r.db.WithContext(ctx).Where("run_id=?", runID).Limit(1).Find(&binding)
	if q.Error != nil {
		return ProgramCommitSnapshot{}, q.Error
	}
	snapshot.Owned, snapshot.LineageDocument = q.RowsAffected != 0, binding.Lineage
	return snapshot, nil
}

func (snapshot ProgramCommitSnapshot) RunLineage() ([]int64, bool, error) {
	if !snapshot.Owned {
		return nil, false, nil
	}
	lineage, err := decodeProgramRunLineage(snapshot.LineageDocument)
	return lineage, true, err
}
