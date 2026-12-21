-- Persist record hashes on durable sample backfill evidence so ordering checks
-- stay indexed when a backlog exists instead of recomputing MD5 per pending row.
CREATE OR REPLACE FUNCTION public.collection_storage_record_hash(record_id text) RETURNS bigint
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE AS $$
    SELECT ('x'||substr(md5(record_id),1,16))::bit(64)::bigint
$$;
CREATE OR REPLACE FUNCTION public.collection_batch_record_hashes(identities jsonb) RETURNS bigint[]
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
    WITH members AS MATERIALIZED (
        SELECT value FROM jsonb_array_elements(CASE WHEN jsonb_typeof(identities)='array'
            THEN identities ELSE '[]'::jsonb END)
    ) SELECT CASE WHEN jsonb_typeof(identities) IS DISTINCT FROM 'array'
        OR EXISTS (SELECT 1 FROM members WHERE jsonb_typeof(value->'recordId') IS DISTINCT FROM 'string' OR value->>'recordId'='')
        THEN NULL::bigint[]
        ELSE ARRAY(SELECT DISTINCT public.collection_storage_record_hash(value->>'recordId') FROM members ORDER BY 1) END
$$;
ALTER TABLE public.uns_collection_storage_sample_backfill
    ADD COLUMN IF NOT EXISTS record_hash bigint GENERATED ALWAYS AS (public.collection_storage_record_hash(record_id)) STORED;
CREATE INDEX IF NOT EXISTS uns_collection_sample_backfill_record_hash
    ON public.uns_collection_storage_sample_backfill(collection_id, record_hash, registered_at)
    WHERE status='pending';
ALTER TABLE public.uns_collection_storage_sample_backfill_batch
    ADD COLUMN IF NOT EXISTS record_hashes bigint[] GENERATED ALWAYS AS (public.collection_batch_record_hashes(identities)) STORED;
CREATE INDEX IF NOT EXISTS uns_collection_sample_backfill_batch_record_hashes
    ON public.uns_collection_storage_sample_backfill_batch USING gin(record_hashes)
    WHERE status='pending';
