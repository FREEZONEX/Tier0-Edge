-- Mirror intents stay out of the delivery queue: the queue's accounting trigger
-- serialises every writer on one row, and an ingest window must never wait on it.
CREATE TABLE IF NOT EXISTS public.uns_collection_storage_window (
    id bigserial PRIMARY KEY,
    window_id uuid NOT NULL UNIQUE,
    collection_id varchar(128) NOT NULL,
    payload jsonb NOT NULL,
    status varchar(16) NOT NULL DEFAULT 'pending',
    attempts integer NOT NULL DEFAULT 0,
    next_retry_time bigint NOT NULL DEFAULT 0,
    last_error text NOT NULL DEFAULT '',
    locked_by varchar(128) NOT NULL DEFAULT '',
    locked_until_time bigint NOT NULL DEFAULT 0,
    created_time timestamptz NOT NULL DEFAULT now(),
    updated_time timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_collection_storage_window_pending
    ON public.uns_collection_storage_window(id) WHERE status='pending';
CREATE INDEX IF NOT EXISTS idx_collection_storage_window_completed
    ON public.uns_collection_storage_window(updated_time) WHERE status='done';
