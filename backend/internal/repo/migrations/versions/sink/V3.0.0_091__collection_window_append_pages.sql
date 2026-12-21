-- Frozen bounded pages survive transport retries, restarts and changed limits.
ALTER TABLE public.uns_collection_storage_window ADD COLUMN IF NOT EXISTS queued_events bigint NOT NULL DEFAULT 0;
ALTER TABLE public.uns_collection_storage_window ADD COLUMN IF NOT EXISTS queued_bytes bigint NOT NULL DEFAULT 0;
-- Legacy intents only saved keys. Reserve the maximum bounded materialized
-- Sample body once at upgrade, without scanning the historical hypertable.
UPDATE public.uns_collection_storage_window
SET queued_events=greatest(1,jsonb_array_length(COALESCE(payload->'samples','[]'::jsonb))),
    queued_bytes=octet_length(payload::text)+greatest(1,jsonb_array_length(COALESCE(payload->'samples','[]'::jsonb)))*528384::bigint
WHERE status='pending' AND queued_events=0;
CREATE INDEX IF NOT EXISTS collection_window_pending_usage
    ON public.uns_collection_storage_window(id) INCLUDE (queued_events,queued_bytes) WHERE status='pending';
CREATE TABLE IF NOT EXISTS public.uns_collection_storage_window_page (
    window_id bigint NOT NULL REFERENCES public.uns_collection_storage_window(id) ON DELETE CASCADE,
    offset_index integer NOT NULL,
    batch_id uuid NOT NULL UNIQUE,
    sample_count integer NOT NULL CHECK (sample_count > 0 AND sample_count <= 16384),
    payload jsonb NOT NULL,
    status varchar(16) NOT NULL DEFAULT 'pending',
    result jsonb,
    confirmed_at timestamptz,
    retention_recovered_at timestamptz,
    PRIMARY KEY(window_id,offset_index)
);
REVOKE ALL ON public.uns_collection_storage_window_page FROM PUBLIC;
ALTER TABLE public.uns_collection_storage_window_page ENABLE ROW LEVEL SECURITY;
CREATE INDEX IF NOT EXISTS collection_window_page_retention_pending
    ON public.uns_collection_storage_window_page(window_id,offset_index)
    WHERE retention_recovered_at IS NULL AND status IN ('done','rejected');
