package repo

import (
	"context"
	"encoding/json"
)

type activeProgramVersionKey struct{ streamID, versionID int64 }

const activeProgramVersionBatchSize = 256

// Read immutable versions for this catalog call in bounded batches. Native
// metadata keys and both identities are joined before numeric projection.
// Missing standalone rows retain Version's existing embedded-history fallback.
func (r *SourceStreamRepo) activeProgramVersions(ctx context.Context, streams []Stream) (map[activeProgramVersionKey]StreamVersion, error) {
	keys := make([][2]string, 0, len(streams))
	for _, stream := range streams {
		if stream.SourceID == 0 && stream.Model == "program" && stream.ID > 0 && stream.ActiveVersion > 0 {
			keys = append(keys, [2]string{sourceKey(stream.ID), sourceKey(stream.ActiveVersion)})
		}
	}
	versions := make(map[activeProgramVersionKey]StreamVersion, len(keys))
	for start := 0; start < len(keys); start += activeProgramVersionBatchSize {
		raw, err := json.Marshal(keys[start:min(start+activeProgramVersionBatchSize, len(keys))])
		if err != nil {
			return nil, err
		}
		var rows []standaloneProgramVersionRow
		// Project numeric identities only from the validated request keys.
		// A join planner must never need to cast unrelated UUID metadata.
		err = r.db.WithContext(ctx).Raw(`WITH matched AS MATERIALIZED (
			SELECT wanted.ids,stream_parent.data AS parent_document,
				deployment.data AS version_document,deployment.created_at
			FROM jsonb_array_elements(?::jsonb) AS wanted(ids)
			JOIN public.uns_meta AS stream_parent ON stream_parent.kind='stream'
				AND stream_parent.id=(wanted.ids->>0) AND stream_parent.data->>'model'<>'script'
			JOIN public.uns_meta AS deployment ON deployment.kind='source_plan'
				AND deployment.id=(wanted.ids->>1) AND deployment.data->>'streamId'=stream_parent.id
				AND jsonb_exists(deployment.data,'programManifest')
		)
		SELECT (ids->>1)::bigint AS id,(ids->>0)::bigint AS stream_id,
			COALESCE((version_document->>'sourceRevision')::bigint,0) AS source_revision,
			COALESCE(version_document->'sourceManifest','[]'::jsonb) AS source_manifest,
			COALESCE(version_document->'programManifest','{}'::jsonb) AS program_manifest,
			COALESCE((version_document->>'activatedAt')::bigint,0) AS activated_at,
			version_document->'document' AS document,created_at,parent_document
		FROM matched`, string(raw)).Scan(&rows).Error
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			version, err := row.version()
			if err != nil {
				return nil, err
			}
			versions[activeProgramVersionKey{version.StreamID, version.ID}] = version
		}
	}
	return versions, nil
}
