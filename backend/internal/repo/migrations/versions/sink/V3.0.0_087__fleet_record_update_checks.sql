-- Cache only immutable Collection checks during fixed-schema Fleet mixed UPDATEs.
-- Preserve the existing trigger names, order, security attributes and all
-- original fallback bodies. Every real UPDATE/identity lock/CDC still runs.
SET LOCAL lock_timeout = '10s';
SELECT pg_advisory_xact_lock(814206108);

CREATE FUNCTION public.fleet_record_batch_owner() RETURNS boolean
LANGUAGE sql STABLE SET search_path = pg_catalog AS $$
 SELECT CASE
  WHEN COALESCE(pg_catalog.current_setting('role',true),'none') NOT IN ('none',session_user::text) THEN false
  WHEN session_user=current_user AND pg_catalog.current_setting('is_superuser')='on' THEN true
  ELSE COALESCE((SELECT r.rolsuper OR (
    r.oid=(SELECT relowner FROM pg_catalog.pg_class WHERE oid='public.uns_meta'::pg_catalog.regclass)
    AND r.oid=(SELECT relowner FROM pg_catalog.pg_class WHERE oid='public.uns_record'::pg_catalog.regclass))
   FROM pg_catalog.pg_roles r WHERE r.rolname=session_user),false)
 END
$$;

CREATE FUNCTION public.begin_fleet_record_updates(p_collection_id text,p_node_id text) RETURNS text
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, public AS $$
DECLARE previous_scope text;
BEGIN
 IF NOT public.fleet_record_batch_owner() THEN RETURN NULL; END IF;
 PERFORM pg_advisory_xact_lock_shared(814206108);
 PERFORM 1 FROM public.uns_meta m JOIN public.uns_storage_inbound_collection i
  ON i.target_collection_id=m.id
  WHERE m.kind='collection' AND m.id=p_collection_id AND m.deleted_at=0 AND m.mount_id IS NULL
    AND (m.origin_node_id='' OR m.origin_node_id=p_node_id) AND i.node_id=p_node_id
  FOR SHARE OF i;
 IF NOT FOUND THEN
  RAISE EXCEPTION 'Fleet Record updates require a live local inbound Collection' USING ERRCODE='42501';
 END IF;
 previous_scope:=COALESCE(current_setting('public.fleet_record_collection',true),'');
 PERFORM set_config('public.fleet_record_collection',p_collection_id,true);
 RETURN previous_scope;
END;
$$;
-- The read-only owner predicate reveals only already-public catalog metadata.
-- Only the actual common table owner may enter the trusted mutation scope.
REVOKE ALL ON FUNCTION public.begin_fleet_record_updates(text,text) FROM PUBLIC;
DO $grant_owner$
DECLARE owner_name text;
BEGIN
 SELECT r.rolname INTO owner_name FROM pg_catalog.pg_roles r
  WHERE r.oid=(SELECT relowner FROM pg_catalog.pg_class WHERE oid='public.uns_meta'::regclass)
    AND r.oid=(SELECT relowner FROM pg_catalog.pg_class WHERE oid='public.uns_record'::regclass);
 IF owner_name IS NOT NULL THEN
  EXECUTE format('GRANT EXECUTE ON FUNCTION public.begin_fleet_record_updates(text,text) TO %I',owner_name);
 END IF;
END;
$grant_owner$;

CREATE OR REPLACE FUNCTION public.sync_mount_write_guard() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog AS $$
DECLARE
    old_collection text;
    new_collection text;
BEGIN

    -- Only fixed-schema authenticated Fleet mixed UPDATEs set this scope.
    -- Custom BEFORE triggers changing identity, collection or source retain
    -- every original guard below; identity locks, constraints and CDC stay on.
    IF TG_OP='UPDATE' AND TG_TABLE_SCHEMA='public' AND TG_TABLE_NAME='uns_record' THEN
        IF OLD.collection_id OPERATOR(pg_catalog.=) pg_catalog.current_setting('public.fleet_record_collection',true)
           AND NEW.collection_id OPERATOR(pg_catalog.=) OLD.collection_id
           AND NEW.id OPERATOR(pg_catalog.=) OLD.id
           AND OLD.source_id IS NULL AND NEW.source_id IS NULL THEN
            IF (session_user OPERATOR(pg_catalog.=) current_user
                AND pg_catalog.current_setting('is_superuser') OPERATOR(pg_catalog.=) 'on'
                AND (pg_catalog.current_setting('role',true) OPERATOR(pg_catalog.=) 'none'
                     OR pg_catalog.current_setting('role',true) OPERATOR(pg_catalog.=) session_user::pg_catalog.text))
               OR public.fleet_record_batch_owner() THEN
                RETURN NEW;
            END IF;
        END IF;
    END IF;
    -- Only sync receivers set this transaction-local flag. The flag must
    -- still be authorized against the session role before permitting a write.
    IF (CASE WHEN current_setting('public.sync_write', true) = 'on'
            THEN public.sync_write_authorized() ELSE false END) THEN
        IF TG_OP = 'DELETE' THEN RETURN OLD; END IF;
        RETURN NEW;
    END IF;
    IF TG_TABLE_NAME = 'uns_meta' THEN
        IF TG_OP <> 'INSERT' AND OLD.mount_id IS NOT NULL THEN
            RAISE EXCEPTION 'mounted UNS resources are read-only'
                USING ERRCODE='42501', CONSTRAINT='sync_mount_readonly';
        END IF;
        IF TG_OP <> 'DELETE' THEN
            IF NEW.mount_id IS NOT NULL THEN
                RAISE EXCEPTION 'mount ownership is reserved for the sync receiver'
                    USING ERRCODE='42501', CONSTRAINT='sync_mount_readonly';
            END IF;
            IF NEW.kind IN ('directory','topic') AND EXISTS (
                SELECT 1 FROM public.uns_meta p
                WHERE p.kind='directory' AND p.id=NEW.data->>'parentId' AND p.mount_id IS NOT NULL
            ) THEN
                RAISE EXCEPTION 'cannot add or move local resources inside a mounted directory'
                    USING ERRCODE='42501', CONSTRAINT='sync_mount_readonly';
            END IF;
        END IF;
    ELSE
        IF TG_OP <> 'INSERT' THEN old_collection := OLD.collection_id; END IF;
        IF TG_OP <> 'DELETE' THEN new_collection := NEW.collection_id; END IF;
        IF EXISTS (SELECT 1 FROM public.uns_meta c WHERE c.kind='collection'
                   AND c.id IN (old_collection,new_collection) AND c.mount_id IS NOT NULL) THEN
            RAISE EXCEPTION 'mounted Collection records and samples are read-only'
                USING ERRCODE='42501', CONSTRAINT='sync_mount_readonly';
        END IF;
    END IF;
    IF TG_OP = 'DELETE' THEN RETURN OLD; END IF;
    RETURN NEW;
END
$$;

CREATE OR REPLACE FUNCTION public.uns_collection_storage_guard() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE cid text;
BEGIN

    -- Only fixed-schema authenticated Fleet mixed UPDATEs set this scope.
    -- Custom BEFORE triggers changing identity, collection or source retain
    -- every original guard below; identity locks, constraints and CDC stay on.
    IF TG_OP='UPDATE' AND TG_TABLE_SCHEMA='public' AND TG_TABLE_NAME='uns_record' THEN
        IF OLD.collection_id OPERATOR(pg_catalog.=) pg_catalog.current_setting('public.fleet_record_collection',true)
           AND NEW.collection_id OPERATOR(pg_catalog.=) OLD.collection_id
           AND NEW.id OPERATOR(pg_catalog.=) OLD.id
           AND OLD.source_id IS NULL AND NEW.source_id IS NULL THEN
            IF (session_user OPERATOR(pg_catalog.=) current_user
                AND pg_catalog.current_setting('is_superuser') OPERATOR(pg_catalog.=) 'on'
                AND (pg_catalog.current_setting('role',true) OPERATOR(pg_catalog.=) 'none'
                     OR pg_catalog.current_setting('role',true) OPERATOR(pg_catalog.=) session_user::pg_catalog.text))
               OR public.fleet_record_batch_owner() THEN
                RETURN NEW;
            END IF;
        END IF;
    END IF;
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
