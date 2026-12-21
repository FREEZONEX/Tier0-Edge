-- NULL identifies pre-migration rows eligible for recovery from an installed Cloud manifest.
-- New rows start without an owner; only the package importer can assign one.
ALTER TABLE public.uns_meta ADD COLUMN native_owner_app text;
ALTER TABLE public.uns_meta ALTER COLUMN native_owner_app SET DEFAULT '';
ALTER TABLE public.uns_meta ADD COLUMN native_app_trash_revision bigint NOT NULL DEFAULT 0;
-- A committed list (including []) fences restore while cross-store runtime cleanup is retried.
ALTER TABLE public.uns_meta ADD COLUMN native_purge_jobs jsonb;
CREATE INDEX uns_meta_native_owner_app ON public.uns_meta(native_owner_app,id)
    WHERE kind='collection' AND native_owner_app<>'';
