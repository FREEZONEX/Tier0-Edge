-- Repair releases retain their blocking scope until normal trusted ACK.
-- Keep per-page barrier checks independent of pending backlog and audit size.
SET LOCAL lock_timeout = '10s';
CREATE INDEX IF NOT EXISTS collection_storage_pending_repair_binding
ON public.uns_collection_storage_outbox
((payload #>> '{policy,centerId}'), (payload #>> '{policy,targetCollectionId}'),
 (payload #>> '{policy,collectionId}'), id)
WHERE status='pending' AND event_type='collection.storage.deliver' AND blocking_scope<>'';
