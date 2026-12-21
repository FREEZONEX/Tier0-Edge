-- Leave room on each heap page for delivery lease updates. Existing rows
-- stay in place and new pages use the lower fillfactor as the queue turns over.
ALTER TABLE public.uns_collection_storage_outbox SET (fillfactor = 60);
