-- Leave room for concurrent leases to stay on the original heap page and
-- avoid rebuilding the Sample identity GIN entries. Existing rows stay put.
SET LOCAL lock_timeout = '10s';
ALTER TABLE public.uns_collection_storage_window SET (fillfactor = 75);
