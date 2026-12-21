-- Retention probes a bounded set of exact Sample keys. Index the frozen
-- identities rather than scanning every pending/rejected window per Sample.
CREATE INDEX IF NOT EXISTS collection_window_retention_sample_keys
 ON public.uns_collection_storage_window USING gin ((payload->'samples') jsonb_path_ops)
 WHERE status IN ('pending','rejected');
CREATE INDEX IF NOT EXISTS collection_window_retention_ambiguous
 ON public.uns_collection_storage_window(collection_id)
 WHERE status IN ('pending','rejected') AND jsonb_typeof(payload->'samples') IS DISTINCT FROM 'array';
