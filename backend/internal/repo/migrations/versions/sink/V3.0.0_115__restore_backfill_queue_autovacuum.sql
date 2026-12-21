-- The small high-churn backfill queue tables must keep accurate statistics and
-- a visible, compact index. Without autovacuum/autoanalyze their pending
-- batches accumulated dead index entries and stale planner estimates, making
-- NextCollectionSampleBackfillBinding scan tens of thousands of dead entries
-- (36-50ms per selection) and serialize checkpoint-time staging. Large
-- retention-staged payload tables remain covered by migration 113.
SET LOCAL lock_timeout = '10s';
ALTER TABLE public.uns_collection_storage_sample_backfill_batch SET (autovacuum_enabled = true);
ALTER TABLE public.uns_collection_storage_sample_binding SET (autovacuum_enabled = true);
