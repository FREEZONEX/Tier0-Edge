ALTER TABLE public.uns_meta ADD COLUMN native_app_alias text;
ALTER TABLE public.uns_meta ADD CONSTRAINT native_app_alias_owned_collection
    CHECK (native_app_alias IS NULL OR (kind='collection' AND mount_id IS NULL AND COALESCE(native_owner_app,'')<>''));
CREATE UNIQUE INDEX uns_meta_native_runtime_alias ON public.uns_meta(native_owner_app,lower(native_app_alias))
    WHERE native_app_alias IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_uns_record_ttl_tombstones ON public.uns_record(collection_id,deleted_at,id)
    WHERE deleted_at IS NOT NULL;
