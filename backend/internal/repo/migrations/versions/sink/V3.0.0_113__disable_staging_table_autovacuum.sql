-- Fleet staging and source-stream receipt tables are high-churn, bounded
-- transfer state. During sustained 15k/s ingestion, insert/analyze thresholds
-- repeatedly scan their large TOASTed payload/result columns and vacuum their
-- rotated tuples/TOAST chunks, competing with WAL commits and checkpoints.
-- Hold their autovacuum/autoanalyze work off; retention still prunes the rows.
SET LOCAL lock_timeout = '10s';
ALTER TABLE public.uns_collection_storage_window SET (autovacuum_enabled = false);
ALTER TABLE public.uns_collection_storage_window_page SET (autovacuum_enabled = false);
ALTER TABLE public.uns_stream_batch_receipt SET (autovacuum_enabled = false);
ALTER TABLE public.uns_collection_storage_sample_backfill_batch SET (autovacuum_enabled = false);
ALTER TABLE public.uns_collection_storage_sample_binding SET (autovacuum_enabled = false);
ALTER TABLE public.uns_stream_diagnostic_minute SET (autovacuum_enabled = false);
