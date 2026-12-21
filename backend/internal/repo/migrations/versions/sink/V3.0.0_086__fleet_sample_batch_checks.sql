-- A Center receiver already validates one local Collection and its authenticated
-- inbound binding under the shared metadata gate. Only a login that could ALTER
-- BOTH guarded tables may reuse that decision for this transaction's COPY.
SET LOCAL lock_timeout = '10s';
SELECT pg_advisory_xact_lock(814206108);

CREATE FUNCTION public.fleet_sample_batch_owner() RETURNS boolean
LANGUAGE sql STABLE SET search_path = pg_catalog AS $$
 SELECT CASE
  WHEN COALESCE(pg_catalog.current_setting('role',true),'none') NOT IN ('none',session_user::text) THEN false
  WHEN session_user=current_user AND pg_catalog.current_setting('is_superuser')='on' THEN true
  ELSE COALESCE((SELECT CASE WHEN r.rolsuper THEN true ELSE
    r.oid=(SELECT relowner FROM pg_catalog.pg_class WHERE oid='public.uns_meta'::pg_catalog.regclass)
    AND r.oid=(SELECT relowner FROM pg_catalog.pg_class WHERE oid='public.uns_sample'::pg_catalog.regclass)
   END FROM pg_catalog.pg_roles r WHERE r.rolname=session_user),false)
 END
$$;

-- The login/effective-role gate is checked before privileged metadata access.
-- A role with INSERT/SELECT/TRIGGER grants, or postgres SET ROLE that role,
-- cannot turn a forged custom GUC into permission to skip the original checks.
CREATE FUNCTION public.begin_fleet_sample_insert(p_collection_id text,p_node_id text) RETURNS text
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, public AS $$
DECLARE previous_scope text;
BEGIN
 IF NOT public.fleet_sample_batch_owner() THEN RETURN NULL; END IF;
 PERFORM pg_advisory_xact_lock_shared(814206108);
 PERFORM 1 FROM public.uns_meta m JOIN public.uns_storage_inbound_collection i
  ON i.target_collection_id=m.id
  WHERE m.kind='collection' AND m.id=p_collection_id AND m.deleted_at=0 AND m.mount_id IS NULL
    AND (m.origin_node_id='' OR m.origin_node_id=p_node_id) AND i.node_id=p_node_id
  FOR SHARE OF i;
 IF NOT FOUND THEN
  RAISE EXCEPTION 'Fleet Sample batch requires a live local inbound Collection'
   USING ERRCODE='42501';
 END IF;
 previous_scope:=COALESCE(current_setting('public.fleet_sample_collection',true),'');
 PERFORM set_config('public.fleet_sample_collection',p_collection_id,true);
 RETURN previous_scope;
END;
$$;
-- The normal external non-owner Backend path does not call these entries.
-- Grant only the actual common owner; database superusers already have access.
REVOKE ALL ON FUNCTION public.fleet_sample_batch_owner() FROM PUBLIC;
REVOKE ALL ON FUNCTION public.begin_fleet_sample_insert(text,text) FROM PUBLIC;
DO $grant_owner$
DECLARE owner_name text;
BEGIN
 SELECT r.rolname INTO owner_name FROM pg_catalog.pg_roles r
  WHERE r.oid=(SELECT relowner FROM pg_catalog.pg_class WHERE oid='public.uns_meta'::regclass)
    AND r.oid=(SELECT relowner FROM pg_catalog.pg_class WHERE oid='public.uns_sample'::regclass);
 IF owner_name IS NOT NULL THEN
  EXECUTE format('GRANT EXECUTE ON FUNCTION public.fleet_sample_batch_owner() TO %I',owner_name);
  EXECUTE format('GRANT EXECUTE ON FUNCTION public.begin_fleet_sample_insert(text,text) TO %I',owner_name);
 END IF;
END;
$grant_owner$;

CREATE OR REPLACE FUNCTION public.check_sample_insert_references() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    collection_deleted bigint;
    collection_mounted boolean;
BEGIN
    -- Only invariant Collection checks are cached. A custom BEFORE trigger
    -- changing source_id or collection_id must still enter the original path.
    -- Record FK checks and the final-key retention tombstone trigger remain on.
    IF COALESCE(pg_catalog.current_setting('public.fleet_sample_collection',true),'') OPERATOR(pg_catalog.=) NEW.collection_id
       AND NEW.source_id IS NULL THEN
        -- PostgreSQL's immutable-to-SQL-user session state identifies the
        -- bundled superuser without a catalog query for every Sample. A
        -- SECURITY DEFINER's current_user alone is never an authorization.
        IF session_user OPERATOR(pg_catalog.=) current_user
           AND pg_catalog.current_setting('is_superuser') OPERATOR(pg_catalog.=) 'on'
           AND (pg_catalog.current_setting('role',true) OPERATOR(pg_catalog.=) 'none'
             OR pg_catalog.current_setting('role',true) OPERATOR(pg_catalog.=) session_user::pg_catalog.text) THEN
            RETURN NEW;
        END IF;
        IF public.fleet_sample_batch_owner() THEN RETURN NEW; END IF;
    END IF;

    IF TG_TABLE_SCHEMA <> 'public' OR TG_TABLE_NAME <> 'uns_sample' THEN
        PERFORM pg_advisory_xact_lock_shared(814206108);
    END IF;
    SELECT deleted_at, mount_id IS NOT NULL INTO collection_deleted, collection_mounted
      FROM public.uns_meta WHERE kind='collection' AND id=NEW.collection_id;
    IF collection_mounted AND current_setting('public.sync_write', true) IS DISTINCT FROM 'on' THEN
        RAISE EXCEPTION 'mounted Collection records and samples are read-only'
            USING ERRCODE='42501', CONSTRAINT='sync_mount_readonly';
    END IF;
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
