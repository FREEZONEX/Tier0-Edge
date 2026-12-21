-- Keep reference and routing checks before a potential ON CONFLICT discard.
-- The normal writer can use one Collection lookup for all three guards.
SET LOCAL lock_timeout = '10s';

CREATE FUNCTION public.check_sample_insert_references() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    collection_deleted bigint;
    collection_mounted boolean;
BEGIN
    -- The parent has uns_sample_metadata_lock BEFORE STATEMENT. Timescale
    -- propagates row triggers to chunks; direct chunk writes need the gate too.
    IF TG_TABLE_SCHEMA <> 'public' OR TG_TABLE_NAME <> 'uns_sample' THEN
        PERFORM pg_advisory_xact_lock_shared(814206108);
    END IF;

    SELECT deleted_at, mount_id IS NOT NULL INTO collection_deleted, collection_mounted
      FROM public.uns_meta WHERE kind='collection' AND id=NEW.collection_id;
    IF collection_mounted AND current_setting('public.sync_write', true) IS DISTINCT FROM 'on' THEN
        RAISE EXCEPTION 'mounted Collection records and samples are read-only'
            USING ERRCODE='42501', CONSTRAINT='sync_mount_readonly';
    END IF;

    -- One expression preserves the caller's SELECT privileges on every routing
    -- relation even when the local instance has no center. The CASE only
    -- executes the remaining lookups when a center is configured.
    IF (CASE WHEN EXISTS (SELECT FROM public.uns_global_storage_policy WHERE id='edge' AND center_id<>'')
        THEN NOT COALESCE(collection_mounted, false)
             AND COALESCE(current_setting('public.collection_storage_write', true), '') <> NEW.collection_id
             AND EXISTS (SELECT FROM public.uns_storage_sync_scope WHERE id='edge'
                         AND (mode='all' OR collection_ids @> jsonb_build_array(NEW.collection_id)))
             AND NOT EXISTS (SELECT FROM public.uns_storage_inbound_collection
                             WHERE target_collection_id=NEW.collection_id)
        ELSE false END) THEN
        RAISE EXCEPTION 'COLLECTION_STORAGE_UNSUPPORTED: writer must use Collection sync routing' USING ERRCODE='23514';
    END IF;
    IF collection_deleted IS DISTINCT FROM 0 THEN
        RAISE EXCEPTION 'missing collection' USING ERRCODE='23503';
    END IF;
    IF NEW.source_id IS NOT NULL AND NOT EXISTS (
        SELECT FROM public.uns_meta WHERE kind='source' AND id=NEW.source_id
            AND (deleted_at=0 OR data->>'schemaVersion'='1')
    ) THEN
        RAISE EXCEPTION 'missing source' USING ERRCODE='23503';
    END IF;
    RETURN NEW;
END $$;

-- When RLS can hide a mount or the caller requests the receiver bypass, the
-- original SECURITY DEFINER guard still sees the row and checks session_user.
DROP TRIGGER aa_sync_mount_readonly ON public.uns_sample;
CREATE TRIGGER aa_sync_mount_readonly BEFORE UPDATE OR DELETE ON public.uns_sample
    FOR EACH ROW EXECUTE FUNCTION public.sync_mount_write_guard();
CREATE TRIGGER aa_sync_mount_readonly_insert BEFORE INSERT ON public.uns_sample
    FOR EACH ROW WHEN (pg_catalog.row_security_active('public.uns_meta'::regclass)
                       OR pg_catalog.current_setting('public.sync_write', true)='on')
    EXECUTE FUNCTION public.sync_mount_write_guard();

DROP TRIGGER uns_collection_storage_sample ON public.uns_sample;
CREATE TRIGGER uns_collection_storage_sample BEFORE UPDATE OR DELETE ON public.uns_sample
    FOR EACH ROW EXECUTE FUNCTION public.uns_collection_storage_guard();
DROP TRIGGER uns_sample_fixed_references ON public.uns_sample;
CREATE TRIGGER uns_sample_fixed_references BEFORE UPDATE OF collection_id,source_id ON public.uns_sample
    FOR EACH ROW EXECUTE FUNCTION public.check_fixed_data_references();
CREATE TRIGGER uns_sample_before_insert BEFORE INSERT ON public.uns_sample
    FOR EACH ROW EXECUTE FUNCTION public.check_sample_insert_references();
