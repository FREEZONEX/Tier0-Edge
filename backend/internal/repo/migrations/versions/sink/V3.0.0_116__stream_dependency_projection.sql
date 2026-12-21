-- Active Program Stream dependencies are a narrow, indexed deletion guard.
-- The immutable active version remains the source of truth; drafts and pending
-- releases are intentionally not projected.
SELECT pg_advisory_xact_lock(814206108);
SET LOCAL lock_timeout = '10s';

CREATE TABLE IF NOT EXISTS public.uns_stream_dependency (
    stream_id BIGINT NOT NULL,
    kind VARCHAR(16) NOT NULL CHECK (kind IN ('collection','topic','source')),
    dependency_id VARCHAR(256) NOT NULL,
    version_id BIGINT NOT NULL CHECK (version_id > 0),
    PRIMARY KEY (stream_id, kind, dependency_id)
);
CREATE INDEX IF NOT EXISTS idx_uns_stream_dependency_lookup
    ON public.uns_stream_dependency (kind, dependency_id, stream_id);
CREATE INDEX IF NOT EXISTS idx_uns_stream_dependency_version
    ON public.uns_stream_dependency (stream_id, version_id);

-- Idempotently seed the projection for installations upgraded with active
-- Program Streams. JSON is parsed only during this migration, never during a
-- dependency deletion lookup.
WITH active AS (
    SELECT public.uns_legacy_numeric_id(s.id) AS stream_id,
           COALESCE((s.data->>'activeVersion')::BIGINT, 0) AS version_id,
           v.data->'programManifest' AS manifest
    FROM public.uns_meta s
    JOIN public.uns_meta v ON v.kind='source_plan' AND v.id=s.data->>'activeVersion'
    WHERE s.kind='stream' AND s.data->>'model'='program' AND s.deleted_at=0
      AND s.data->>'status'='enabled'
      AND public.uns_legacy_numeric_id(s.id) IS NOT NULL
      AND COALESCE((s.data->>'activeVersion')::BIGINT,0)>0
      AND COALESCE((v.data->>'activatedAt')::BIGINT,0)>0
      AND jsonb_typeof(v.data->'programManifest')='object'
), dependencies AS (
    SELECT a.stream_id,a.version_id,'source'::text AS kind,entry.value->>'id' AS dependency_id
    FROM active a CROSS JOIN LATERAL jsonb_array_elements(
      CASE WHEN jsonb_typeof(a.manifest->'sources')='array' THEN a.manifest->'sources' ELSE '[]'::jsonb END
    ) entry(value)
    WHERE COALESCE(entry.value->>'id','')<>''
    UNION ALL
    SELECT a.stream_id,a.version_id,'topic',entry.value->>'topicId'
    FROM active a CROSS JOIN LATERAL jsonb_array_elements(
      CASE WHEN jsonb_typeof(a.manifest->'topics')='array' THEN a.manifest->'topics' ELSE '[]'::jsonb END
    ) entry(value)
    WHERE COALESCE(entry.value->>'topicId','')<>'' AND COALESCE(entry.value->>'location','')<>'cloud'
    UNION ALL
    SELECT a.stream_id,a.version_id,'collection',entry.value->>'collectionId'
    FROM active a CROSS JOIN LATERAL jsonb_array_elements(
      CASE WHEN jsonb_typeof(a.manifest->'topics')='array' THEN a.manifest->'topics' ELSE '[]'::jsonb END
    ) entry(value)
    WHERE COALESCE(entry.value->>'collectionId','')<>'' AND COALESCE(entry.value->>'location','')<>'cloud'
    UNION ALL
    SELECT a.stream_id,a.version_id,'collection',binding.value->>'collectionId'
    FROM active a CROSS JOIN LATERAL jsonb_array_elements(
      CASE WHEN jsonb_typeof(a.manifest->'_unsBindings')='array' THEN a.manifest->'_unsBindings' ELSE '[]'::jsonb END
    ) binding(value)
    WHERE COALESCE(binding.value->>'collectionId','')<>''
      AND COALESCE(binding.value->'reference'->>'location','')<>'cloud'
    UNION ALL
    SELECT a.stream_id,a.version_id,'collection',dependency.value#>>'{}'
    FROM active a CROSS JOIN LATERAL jsonb_array_elements(
      CASE WHEN jsonb_typeof(a.manifest->'_unsBindings')='array' THEN a.manifest->'_unsBindings' ELSE '[]'::jsonb END
    ) binding(value)
    CROSS JOIN LATERAL jsonb_array_elements(
      CASE WHEN jsonb_typeof(binding.value->'collectionDependencies')='array' THEN binding.value->'collectionDependencies' ELSE '[]'::jsonb END
    ) dependency(value)
    WHERE COALESCE(dependency.value#>>'{}','')<>''
      AND COALESCE(binding.value->'reference'->>'location','')<>'cloud'
    UNION ALL
    -- Older immutable topic bindings did not persist field-view Collection
    -- closures. Recover them from the retained Topic metadata at upgrade time.
    SELECT a.stream_id,a.version_id,'collection',COALESCE(t.data->>'collectionId',field.value->>'collectionId')
    FROM active a CROSS JOIN LATERAL jsonb_array_elements(
      CASE WHEN jsonb_typeof(a.manifest->'topics')='array' THEN a.manifest->'topics' ELSE '[]'::jsonb END
    ) entry(value)
    JOIN public.uns_meta t ON t.kind='topic' AND t.id=entry.value->>'topicId'
    LEFT JOIN LATERAL jsonb_array_elements(
      CASE WHEN jsonb_typeof(t.data->'fields')='array' THEN t.data->'fields' ELSE '[]'::jsonb END
    ) field(value) ON true
    WHERE COALESCE(entry.value->>'topicId','')<>'' AND COALESCE(entry.value->>'location','')<>'cloud'
      AND COALESCE(t.data->>'collectionId',field.value->>'collectionId','')<>''
)
INSERT INTO public.uns_stream_dependency(stream_id,kind,dependency_id,version_id)
SELECT DISTINCT stream_id,kind,dependency_id,version_id FROM dependencies
WHERE dependency_id IS NOT NULL AND dependency_id<>''
ON CONFLICT(stream_id,kind,dependency_id) DO UPDATE SET version_id=EXCLUDED.version_id;

-- The dependency stop reason is stable in diagnostics and must not collapse to
-- EXECUTION_FAILED when existing runs are terminalized.
CREATE OR REPLACE FUNCTION public.stream_diagnostic_error_code(outcome text, summary jsonb) RETURNS text
LANGUAGE sql IMMUTABLE SET search_path=pg_catalog AS $$
    SELECT CASE
        WHEN outcome='unknown' THEN 'RESULT_UNKNOWN'
        WHEN outcome NOT IN ('failed','partial-failure') THEN ''
        WHEN summary->>'errorCode' IN (
            'SCRIPT_EXCEPTION','SCRIPT_REJECTION','SCRIPT_UNHANDLED_REJECTION','RUNTIME_UNAVAILABLE',
            'EXECUTION_FORBIDDEN','SOURCE_READ_FAILED','NATIVE_OPERATION_FAILED','STREAM_DEPENDENCY_DELETED',
            'HOST_CALL_FAILED','EXECUTION_FAILED','RESULT_UNKNOWN','SCRIPT_TIMEOUT','SCRIPT_INVALID','OUTPUT_INVALID_output',
            'COMPUTED_CONSTRAINT_FAILED','SINK_COMMIT_FAILED','SOURCE_SQL_FAILED','SOURCE_SQL_INVALID','SOURCE_SQL_OBJECT_NOT_FOUND',
            'SOURCE_SQL_PERMISSION_DENIED','SOURCE_SQL_AUTH_FAILED','SOURCE_READ_TIMEOUT','SOURCE_DNS_FAILED','SOURCE_TLS_FAILED',
            'SOURCE_CONNECTION_REFUSED','SOURCE_DEVICE_CONNECT_FAILED','SOURCE_DEVICE_SESSION_FAILED','SOURCE_CREDENTIAL_UNAVAILABLE',
            'SOURCE_NODE_READ_FAILED','SOURCE_PREVIEW_NO_SAMPLE','SOURCE_PREVIEW_WATCH_FAILED','SOURCE_RESPONSE_INVALID',
            'SOURCE_CURSOR_INVALID','SOURCE_FILE_CHANGED','SOURCE_SNAPSHOT_CORRUPT','SOURCE_TABLE_MISSING','SOURCE_KEY_INVALID',
            'SOURCE_FILE_INCOMPLETE','SOURCE_RESOURCE_LIMIT','SOURCE_FILE_AUTH_REJECTED','SOURCE_FILE_VERSION_UNAVAILABLE',
            'SOURCE_RESPONSE_PARTIAL','SOURCE_JOB_FAILED','SOURCE_JOB_OUTCOME_UNKNOWN','SOURCE_CALL_FORBIDDEN','EDGE_SOURCE_REFERENCE_REJECTED'
        ) OR summary->>'errorCode' ~ '^SOURCE_HTTP_[345][0-9]{2}$' THEN summary->>'errorCode'
        WHEN outcome='partial-failure' AND summary->>'phase'='uns-commit' THEN 'SINK_COMMIT_FAILED'
        ELSE 'EXECUTION_FAILED' END;
$$;
REVOKE ALL ON FUNCTION public.stream_diagnostic_error_code(text,jsonb) FROM PUBLIC;
