SET LOCAL lock_timeout = '10s';

INSERT INTO public.uns_storage_queue_budget(budget_id,max_events,max_deliveries,max_bytes)
    VALUES ('collection-storage',100000,200000,1073741824) ON CONFLICT DO NOTHING;

-- A destination snapshot is shared by all overflow rows for that binding epoch.
-- No Sample value is copied into this recovery metadata.
CREATE TABLE IF NOT EXISTS public.uns_collection_storage_sample_binding (
    id uuid PRIMARY KEY,
    policy jsonb NOT NULL,
    last_scan_at timestamptz NOT NULL DEFAULT 'epoch'
);
REVOKE ALL ON public.uns_collection_storage_sample_binding FROM PUBLIC;
ALTER TABLE public.uns_collection_storage_sample_binding ENABLE ROW LEVEL SECURITY;

-- Chunk expiration bypasses row triggers. Retain the compact source identities
-- separately so a disappeared recovery copy is a visible, exact missing state.
CREATE TABLE IF NOT EXISTS public.uns_collection_storage_sample_backfill (
    binding_id uuid NOT NULL REFERENCES public.uns_collection_storage_sample_binding(id),
    collection_id varchar(128) NOT NULL,
    record_id varchar(128) NOT NULL,
    sample_time timestamptz(3) NOT NULL,
    generation xid8 NOT NULL,
    status varchar(16) NOT NULL DEFAULT 'pending',
    last_error text NOT NULL DEFAULT '',
    registered_at timestamptz NOT NULL DEFAULT statement_timestamp(),
    last_scan_at timestamptz NOT NULL DEFAULT 'epoch',
    PRIMARY KEY(binding_id,collection_id,record_id,sample_time,generation)
);
CREATE INDEX IF NOT EXISTS uns_collection_sample_backfill_pending
    ON public.uns_collection_storage_sample_backfill(binding_id,last_scan_at,sample_time,collection_id,record_id)
    WHERE status='pending';
REVOKE ALL ON public.uns_collection_storage_sample_backfill FROM PUBLIC;
ALTER TABLE public.uns_collection_storage_sample_backfill ENABLE ROW LEVEL SECURITY;

ALTER TABLE public.uns_sample ADD COLUMN IF NOT EXISTS edge_storage_binding_id uuid;
CREATE INDEX IF NOT EXISTS uns_sample_storage_backfill
    ON public.uns_sample (edge_storage_binding_id, time, collection_id, record_id)
    WHERE edge_storage_binding_id IS NOT NULL;

-- Explicit row deletion and mutation must not destroy the only recovery copy.
-- Clearing the internal marker after durable enqueue restores ordinary behavior.
CREATE FUNCTION public.protect_sample_storage_backfill() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.edge_storage_binding_id IS NOT NULL THEN
        IF TG_OP='DELETE' THEN
            RAISE EXCEPTION 'COLLECTION_STORAGE_BACKFILL_PENDING: Sample is awaiting durable upload' USING ERRCODE='23514';
        END IF;
        IF (NEW.collection_id,NEW.record_id,NEW.time,NEW.data,NEW.quality,NEW.edge_retention_generation)
           IS DISTINCT FROM
           (OLD.collection_id,OLD.record_id,OLD.time,OLD.data,OLD.quality,OLD.edge_retention_generation) THEN
            RAISE EXCEPTION 'COLLECTION_STORAGE_BACKFILL_PENDING: Sample recovery copy is immutable' USING ERRCODE='23514';
        END IF;
    END IF;
    IF TG_OP='DELETE' THEN RETURN OLD; END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER uns_sample_storage_backfill_guard BEFORE UPDATE OR DELETE ON public.uns_sample
    FOR EACH ROW EXECUTE FUNCTION public.protect_sample_storage_backfill();
REVOKE ALL ON FUNCTION public.protect_sample_storage_backfill() FROM PUBLIC;
