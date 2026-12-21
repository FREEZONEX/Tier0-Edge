CREATE INDEX IF NOT EXISTS idx_stream_durable_batch_compaction
ON public.uns_stream_batch_receipt(created_at)
WHERE replay_expires_at<=0 AND pending_events IS NULL AND input_count>0 AND batch_id LIKE 'raw2.%';
