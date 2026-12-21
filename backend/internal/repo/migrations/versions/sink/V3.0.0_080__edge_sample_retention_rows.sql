SET LOCAL lock_timeout = '10s';

ALTER TABLE public.uns_edge_sample_retention_policy ADD COLUMN IF NOT EXISTS row_ttl_adopted boolean NOT NULL DEFAULT false;

CREATE INDEX IF NOT EXISTS uns_edge_sample_retention_confirmed_time
    ON public.uns_edge_sample_retention_delivery (sample_time, collection_id, record_id)
    WHERE confirmed_at IS NOT NULL AND removed_at IS NULL;

-- Include frozen pending keys even when the event predates the proof ledger.
-- Empty record IDs and null times preserve ambiguity for malformed old events.
CREATE INDEX IF NOT EXISTS uns_edge_sample_retention_pending_key
    ON public.uns_collection_storage_outbox ((payload #>> '{policy,collectionId}'),
        (COALESCE(CASE WHEN jsonb_typeof(payload #> '{value,recordId}')='string' THEN payload #>> '{value,recordId}' END, '')),
        (COALESCE(CASE WHEN jsonb_typeof(payload #> '{value,time}')='number' THEN payload #> '{value,time}' END, 'null'::jsonb)))
    WHERE status='pending' AND event_type='collection.storage.deliver'
        AND (payload->>'kind'='sample' OR jsonb_typeof(payload #> '{value,sample}')='object');
