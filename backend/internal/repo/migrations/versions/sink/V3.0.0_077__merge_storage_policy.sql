-- Preserve each policy section independently, including unset sections.
SET LOCAL lock_timeout = '10s';
SELECT pg_advisory_xact_lock(814206108);
LOCK TABLE public.uns_global_storage_policy, public.uns_storage_sync_scope, public.uns_storage_upload_policy
    IN ACCESS EXCLUSIVE MODE;

INSERT INTO public.uns_storage_policy(id, destination_mode, destination_revision, center_id, destination_updated_at)
SELECT id, mode, revision, center_id, updated_at FROM public.uns_global_storage_policy
ON CONFLICT (id) DO UPDATE SET destination_mode=EXCLUDED.destination_mode,
    destination_revision=EXCLUDED.destination_revision, center_id=EXCLUDED.center_id,
    destination_updated_at=EXCLUDED.destination_updated_at;

INSERT INTO public.uns_storage_policy(id, scope_mode, collection_ids, scope_revision)
SELECT id, mode, collection_ids, revision FROM public.uns_storage_sync_scope
ON CONFLICT (id) DO UPDATE SET scope_mode=EXCLUDED.scope_mode,
    collection_ids=EXCLUDED.collection_ids, scope_revision=EXCLUDED.scope_revision;

INSERT INTO public.uns_storage_policy(id, upload_mode, flush_interval_ms, upload_revision, upload_effective_at_ms)
SELECT id, mode, flush_interval_ms, revision, effective_at_ms FROM public.uns_storage_upload_policy
ON CONFLICT (id) DO UPDATE SET upload_mode=EXCLUDED.upload_mode,
    flush_interval_ms=EXCLUDED.flush_interval_ms, upload_revision=EXCLUDED.upload_revision,
    upload_effective_at_ms=EXCLUDED.upload_effective_at_ms;

CREATE OR REPLACE FUNCTION public.uns_collection_storage_guard() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE cid text;
BEGIN
 IF TG_OP='DELETE' THEN cid:=OLD.collection_id; ELSE cid:=NEW.collection_id; END IF;
 IF EXISTS(SELECT 1 FROM public.uns_storage_policy WHERE id='edge' AND center_id<>''
    AND (scope_mode='all' OR collection_ids @> jsonb_build_array(cid)))
 AND NOT EXISTS(SELECT 1 FROM public.uns_storage_inbound_collection WHERE target_collection_id=cid)
 AND NOT EXISTS(SELECT 1 FROM public.uns_meta WHERE kind='collection' AND id=cid AND mount_id IS NOT NULL)
 AND COALESCE(current_setting('public.collection_storage_write',true),'')<>cid THEN
 RAISE EXCEPTION 'COLLECTION_STORAGE_UNSUPPORTED: writer must use Collection sync routing' USING ERRCODE='23514';
 END IF;
 IF TG_OP='DELETE' THEN RETURN OLD; ELSE RETURN NEW; END IF;
END $$;

CREATE OR REPLACE FUNCTION public.check_sample_insert_references() RETURNS trigger LANGUAGE plpgsql AS $$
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
    IF (CASE WHEN EXISTS (SELECT FROM public.uns_storage_policy WHERE id='edge' AND center_id<>''
                     AND (scope_mode='all' OR collection_ids @> jsonb_build_array(NEW.collection_id)))
        THEN NOT COALESCE(collection_mounted, false)
             AND COALESCE(current_setting('public.collection_storage_write', true), '') <> NEW.collection_id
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

DROP TABLE public.uns_global_storage_policy, public.uns_storage_sync_scope, public.uns_storage_upload_policy;
