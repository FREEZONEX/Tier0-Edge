package repo

import (
	"backend/internal/domain/sourcehealth"
	"context"
	"encoding/json"
	"gorm.io/gorm"
)

// Keep current and staged releases isolated. The metadata gate and row locks
// fence a late flush against Source reconfiguration or Stream redeployment.
func (r *SourceStreamRepo) RecordStreamOPCUAAcquisition(ctx context.Context, streamID, versionID int64, entryID string, sourceID, revision int64, update sourcehealth.OPCUAAcquisition) error {
	if update.Latest == nil || streamID <= 0 || versionID <= 0 {
		return ErrInvalidArgument
	}
	return streamRuntimeTransaction(ctx, r.db, false, func(tx *gorm.DB) error {
		var active bool
		if err := tx.Raw(`SELECT true FROM public.uns_meta src, public.uns_meta st
        WHERE src.kind='source' AND src.id=? AND src.deleted_at=0 AND (src.data->>'configRevision')::bigint=?
          AND coalesce(src.data->>'desiredState','enabled')<>'disabled'
          AND st.kind='stream' AND st.id=? AND st.deleted_at=0 AND
          ((st.data->>'status'='enabled' AND st.data->>'activeVersion'=?) OR st.data->>'pendingVersion'=?)
        FOR SHARE OF src,st`, sourceKey(sourceID), revision, sourceKey(streamID), sourceKey(versionID), sourceKey(versionID)).Scan(&active).Error; err != nil {
			return err
		}
		if !active {
			return ErrConflict
		}
		if err := tx.Exec(`INSERT INTO public.uns_stream_opcua_acquisition(stream_id,version_id,entry_id,source_id,config_revision,observation)
        VALUES(?,?,?,?,?,'{}'::jsonb) ON CONFLICT DO NOTHING`, streamID, versionID, entryID, sourceID, revision).Error; err != nil {
			return err
		}
		var row struct {
			ConfigRevision int64
			Observation    string
		}
		const key = " WHERE stream_id=? AND version_id=? AND entry_id=? AND source_id=?"
		if err := tx.Raw("SELECT config_revision,observation FROM public.uns_stream_opcua_acquisition"+key+" FOR UPDATE", streamID, versionID, entryID, sourceID).Scan(&row).Error; err != nil {
			return err
		}
		var observed sourcehealth.OPCUAAcquisition
		if row.ConfigRevision == revision {
			if err := json.Unmarshal([]byte(row.Observation), &observed); err != nil {
				return err
			}
		}
		if !observed.Merge(update) {
			return nil
		}
		raw, err := json.Marshal(observed)
		if err != nil {
			return err
		}
		return tx.Exec("UPDATE public.uns_stream_opcua_acquisition SET config_revision=?, observation=?::jsonb"+key, revision, string(raw), streamID, versionID, entryID, sourceID).Error
	})
}

func readStreamOPCUAAcquisition(tx *gorm.DB, streamID, versionID int64) ([]sourcehealth.OPCUAAcquisition, error) {
	var rows []struct {
		EntryID                  string
		SourceID, ConfigRevision int64
		Observation              string
	}
	err := tx.Raw(`SELECT a.entry_id,a.source_id,a.config_revision,a.observation FROM public.uns_stream_opcua_acquisition a
    JOIN public.uns_meta src ON src.kind='source' AND src.id=a.source_id::text AND src.deleted_at=0
    AND (src.data->>'configRevision')::bigint=a.config_revision
    WHERE a.stream_id=? AND a.version_id=? ORDER BY a.entry_id,a.source_id`, streamID, versionID).Scan(&rows).Error
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	result := make([]sourcehealth.OPCUAAcquisition, 0, len(rows))
	for _, row := range rows {
		var update sourcehealth.OPCUAAcquisition
		if err := json.Unmarshal([]byte(row.Observation), &update); err != nil {
			return nil, err
		}
		stamp := func(obs *sourcehealth.OPCUAObservation) {
			if obs != nil {
				obs.SourceID, obs.ConfigRevision, obs.EntryID = row.SourceID, row.ConfigRevision, row.EntryID
			}
		}
		stamp(update.Latest)
		stamp(update.LastFailure)
		for i := range update.Batches {
			stamp(&update.Batches[i])
		}
		update.StreamID, update.VersionID, update.SourceID, update.ConfigRevision, update.EntryID = streamID, versionID, row.SourceID, row.ConfigRevision, row.EntryID
		result = append(result, update)
	}
	return result, nil
}
