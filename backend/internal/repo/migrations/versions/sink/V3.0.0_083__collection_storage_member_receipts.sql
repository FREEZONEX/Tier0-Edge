SET LOCAL lock_timeout = '10s';

ALTER TABLE public.uns_collection_storage_outbox ADD COLUMN IF NOT EXISTS blocking_scope varchar(16) NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS collection_storage_rejected_parent
    ON public.uns_collection_storage_outbox ((payload #>> '{policy,centerId}'), (payload #>> '{policy,targetCollectionId}'),
        (payload #>> '{policy,collectionId}'), (payload #>> '{value,recordId}'), id)
    WHERE status IN ('rejected','blocked') AND blocking_scope<>'';
CREATE INDEX IF NOT EXISTS collection_storage_parked_sample
    ON public.uns_collection_storage_outbox ((payload #>> '{policy,collectionId}'), (payload #>> '{value,recordId}'))
    WHERE status IN ('rejected','blocked') AND event_type='collection.storage.deliver';
