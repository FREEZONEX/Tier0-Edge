CREATE TABLE IF NOT EXISTS public.uns_storage_upload_policy (
 id text PRIMARY KEY CHECK(id='edge'),
 mode text NOT NULL CHECK(mode IN ('immediate','periodic')),
 flush_interval_ms bigint,
 revision bigint NOT NULL CHECK(revision>0),
 effective_at_ms bigint NOT NULL,
 CHECK ((mode='immediate' AND flush_interval_ms IS NULL) OR
        (mode='periodic' AND flush_interval_ms IS NOT NULL AND flush_interval_ms BETWEEN 1000 AND 3600000))
);
REVOKE ALL ON public.uns_storage_upload_policy FROM PUBLIC;
ALTER TABLE public.uns_storage_upload_policy ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.uns_collection_storage_outbox ADD COLUMN IF NOT EXISTS release_at_ms bigint NOT NULL DEFAULT 0;
ALTER TABLE public.uns_collection_storage_outbox ADD COLUMN IF NOT EXISTS upload_policy_revision bigint;
