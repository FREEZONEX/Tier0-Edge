-- The sample identity index and collection sync-history index were duplicating
-- the 64-byte record_id on every inserted Sample. At 15k Samples/s that drove
-- multi-GB index growth and WAL/page writeback while each staging lookup also
-- joined the existing primary key (collection_id, record_id, time).
-- Keep the lookup-leading columns in slim indexes; heap fetches resolve the
-- exact Record identity. PostgreSQL btree deduplication also collapses the
-- many Samples that share one millisecond timestamp.
SET LOCAL lock_timeout = '10s';
DROP INDEX IF EXISTS public.idx_uns_sample_sync_history;
CREATE INDEX idx_uns_sample_sync_history ON public.uns_sample (collection_id, time);

DROP INDEX IF EXISTS public.uns_sample_storage_backfill;
CREATE INDEX uns_sample_storage_backfill ON public.uns_sample (edge_storage_binding_id, collection_id, time)
    WHERE edge_storage_binding_id IS NOT NULL;
