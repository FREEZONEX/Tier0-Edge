SET LOCAL lock_timeout = '10s';

CREATE TABLE IF NOT EXISTS public.uns_collection_storage_sample_backfill_batch (
    id bigserial PRIMARY KEY,
    binding_id uuid NOT NULL REFERENCES public.uns_collection_storage_sample_binding(id),
    collection_id varchar(128) NOT NULL,
    generation xid8 NOT NULL,
    identities jsonb NOT NULL CHECK (jsonb_typeof(identities) = 'array' AND jsonb_array_length(identities) > 0),
    status varchar(16) NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'missing', 'oversized')),
    last_error text NOT NULL DEFAULT '',
    registered_at timestamptz NOT NULL DEFAULT statement_timestamp(),
    last_scan_at timestamptz NOT NULL DEFAULT 'epoch'
);
CREATE INDEX IF NOT EXISTS uns_collection_sample_backfill_batch_pending
    ON public.uns_collection_storage_sample_backfill_batch(binding_id, last_scan_at, id)
    WHERE status = 'pending';
CREATE INDEX IF NOT EXISTS uns_collection_sample_backfill_batch_collection
    ON public.uns_collection_storage_sample_backfill_batch(collection_id, id)
    WHERE status = 'pending';
CREATE INDEX IF NOT EXISTS uns_collection_sample_backfill_batch_generation
    ON public.uns_collection_storage_sample_backfill_batch(collection_id, generation);
REVOKE ALL ON public.uns_collection_storage_sample_backfill_batch FROM PUBLIC;
ALTER TABLE public.uns_collection_storage_sample_backfill_batch ENABLE ROW LEVEL SECURITY;

CREATE OR REPLACE FUNCTION public.protect_sample_storage_backfill() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, public AS $$
BEGIN
    IF OLD.edge_storage_binding_id IS NOT NULL AND (
        pg_catalog.row_security_active('public.uns_collection_storage_sample_backfill'::pg_catalog.regclass)
        OR pg_catalog.row_security_active('public.uns_collection_storage_sample_backfill_batch'::pg_catalog.regclass)
        OR EXISTS (
            SELECT 1 FROM public.uns_collection_storage_sample_backfill k
            WHERE k.binding_id=OLD.edge_storage_binding_id AND k.collection_id=OLD.collection_id
              AND k.record_id=OLD.record_id AND k.sample_time=OLD.time AND k.generation=OLD.edge_retention_generation
        )
        OR EXISTS (
            SELECT 1 FROM public.uns_collection_storage_sample_backfill_batch b
            WHERE b.binding_id=OLD.edge_storage_binding_id AND b.collection_id=OLD.collection_id
              AND b.generation=OLD.edge_retention_generation
              AND b.identities @> jsonb_build_array(jsonb_build_object('recordId',OLD.record_id,
                  'time',(extract(epoch FROM OLD.time)*1000)::bigint))
        )
    ) THEN
        IF TG_OP='DELETE' THEN
            RAISE EXCEPTION 'COLLECTION_STORAGE_BACKFILL_PENDING: Sample is awaiting durable upload' USING ERRCODE='23514';
        END IF;
        IF (NEW.collection_id,NEW.record_id,NEW.time,NEW.data,NEW.quality,NEW.edge_retention_generation,NEW.edge_storage_binding_id)
           IS DISTINCT FROM
           (OLD.collection_id,OLD.record_id,OLD.time,OLD.data,OLD.quality,OLD.edge_retention_generation,OLD.edge_storage_binding_id) THEN
            RAISE EXCEPTION 'COLLECTION_STORAGE_BACKFILL_PENDING: Sample recovery copy is immutable' USING ERRCODE='23514';
        END IF;
    END IF;
    IF TG_OP='DELETE' THEN RETURN OLD; END IF;
    RETURN NEW;
END;
$$;
REVOKE ALL ON FUNCTION public.protect_sample_storage_backfill() FROM PUBLIC;

CREATE OR REPLACE FUNCTION public.collection_window_record_hashes(doc jsonb) RETURNS bigint[]
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
    WITH members AS MATERIALIZED (
        SELECT value FROM jsonb_array_elements(CASE WHEN jsonb_typeof(doc->'samples')='array'
            THEN doc->'samples' ELSE '[]'::jsonb END)
    ) SELECT CASE WHEN jsonb_typeof(doc->'samples') IS DISTINCT FROM 'array'
        OR EXISTS (SELECT 1 FROM members WHERE jsonb_typeof(value->'recordId') IS DISTINCT FROM 'string' OR value->>'recordId'='')
        THEN NULL::bigint[]
        ELSE ARRAY(SELECT DISTINCT ('x'||substr(md5(value->>'recordId'),1,16))::bit(64)::bigint FROM members ORDER BY 1) END
$$;
ALTER TABLE public.uns_collection_storage_window ADD COLUMN IF NOT EXISTS sample_record_hashes bigint[];
CREATE OR REPLACE FUNCTION public.set_collection_window_record_hashes() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    NEW.sample_record_hashes := public.collection_window_record_hashes(NEW.payload);
    RETURN NEW;
END;
$$;
DROP TRIGGER IF EXISTS collection_window_record_hashes ON public.uns_collection_storage_window;
CREATE TRIGGER collection_window_record_hashes BEFORE INSERT OR UPDATE OF payload,sample_record_hashes
    ON public.uns_collection_storage_window FOR EACH ROW EXECUTE FUNCTION public.set_collection_window_record_hashes();
