-- Retain the accepted members of a migrated outbox page as one unit until
-- the Edge retention worker materializes its cleanup evidence.
CREATE TABLE public.uns_collection_legacy_sample_batch_ack (
    batch_id text PRIMARY KEY,
    event_ids jsonb NOT NULL CHECK (jsonb_typeof(event_ids)='array'),
    acked_at timestamptz NOT NULL DEFAULT statement_timestamp()
);
REVOKE ALL ON public.uns_collection_legacy_sample_batch_ack FROM PUBLIC;
ALTER TABLE public.uns_collection_legacy_sample_batch_ack ENABLE ROW LEVEL SECURITY;
