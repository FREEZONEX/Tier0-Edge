-- Ordinary App Sample batches retain their parent and tombstone contract.
-- This scope is only a trusted owner-login optimization, never HTTP permission
-- or a credential carried by a custom GUC. The caller brackets COPY only; no
-- Record, metadata or policy DML may be interleaved before end/rollback.
SET LOCAL lock_timeout = '10s';
SELECT pg_advisory_xact_lock(814206108);
LOCK TABLE public.uns_sample IN ACCESS EXCLUSIVE MODE;

CREATE FUNCTION public.end_local_sample_append_batch() RETURNS void
LANGUAGE plpgsql SET search_path = pg_catalog, public AS $$
BEGIN
 PERFORM set_config('public.local_sample_batch_collection','',true);
 PERFORM set_config('public.local_sample_batch_record','',true);
 PERFORM set_config('public.local_sample_batch_min_time','',true);
 PERFORM set_config('public.local_sample_batch_max_time','',true);
END
$$;
REVOKE ALL ON FUNCTION public.end_local_sample_append_batch() FROM PUBLIC;

-- Trigger predicates are called by ordinary writers. SQL CASE prepares every
-- branch, so the predicate must not reference a function with owner-only
-- EXECUTE privileges. Inspect the caller's role and the same two table owners.
CREATE FUNCTION public.sample_insert_scope_owner() RETURNS boolean
LANGUAGE sql STABLE SET search_path = pg_catalog AS $$
 SELECT CASE
  WHEN NOT(COALESCE(current_setting('role',true),'none') OPERATOR(pg_catalog.=) 'none'
   OR current_setting('role',true) OPERATOR(pg_catalog.=) session_user::text) THEN false
  WHEN session_user::text OPERATOR(pg_catalog.=) current_user::text AND current_setting('is_superuser') OPERATOR(pg_catalog.=) 'on' THEN true
  ELSE EXISTS(SELECT 1 FROM pg_roles r WHERE r.rolname=session_user AND
   (r.rolsuper OR (r.oid=(SELECT relowner FROM pg_class WHERE oid='public.uns_meta'::regclass)
    AND r.oid=(SELECT relowner FROM pg_class WHERE oid='public.uns_sample'::regclass))))
 END
$$;

CREATE OR REPLACE FUNCTION public.fleet_replica_sample_insert_scope(p_collection_id text,p_source_id text)
RETURNS boolean LANGUAGE sql STABLE AS $$
 SELECT CASE
  WHEN p_source_id IS NOT NULL OR NOT COALESCE(p_collection_id OPERATOR(pg_catalog.=)
   NULLIF(pg_catalog.current_setting('public.fleet_replica_sample_collection',true),''),false) THEN false
  WHEN NOT(COALESCE(pg_catalog.current_setting('role',true),'none') OPERATOR(pg_catalog.=) 'none'
   OR pg_catalog.current_setting('role',true) OPERATOR(pg_catalog.=) session_user::pg_catalog.text) THEN false
  WHEN session_user::pg_catalog.text OPERATOR(pg_catalog.=) current_user::pg_catalog.text
   AND pg_catalog.current_setting('is_superuser') OPERATOR(pg_catalog.=) 'on' THEN true
  ELSE public.sample_insert_scope_owner()
 END
$$;

-- Keep this expression inlineable. Non-superuser logins use the original row
-- guards, so there is no per-row catalog lookup in the supported hot path.
CREATE FUNCTION public.local_sample_append_batch_scope(p_collection_id text,p_record_id text,p_time timestamptz,p_source_id text)
RETURNS boolean LANGUAGE sql STABLE AS $$
 SELECT CASE
  WHEN p_source_id IS NOT NULL OR NOT COALESCE(p_collection_id OPERATOR(pg_catalog.=)
   NULLIF(pg_catalog.current_setting('public.local_sample_batch_collection',true),''),false)
   OR NOT COALESCE(p_record_id OPERATOR(pg_catalog.=)
   NULLIF(pg_catalog.current_setting('public.local_sample_batch_record',true),''),false) THEN false
  WHEN NOT(COALESCE(pg_catalog.current_setting('role',true),'none') OPERATOR(pg_catalog.=) 'none'
   OR pg_catalog.current_setting('role',true) OPERATOR(pg_catalog.=) session_user::pg_catalog.text) THEN false
  WHEN session_user::pg_catalog.text OPERATOR(pg_catalog.=) current_user::pg_catalog.text
   AND pg_catalog.current_setting('is_superuser') OPERATOR(pg_catalog.=) 'on'
   THEN COALESCE(p_time OPERATOR(pg_catalog.>=) NULLIF(pg_catalog.current_setting('public.local_sample_batch_min_time',true),'')::pg_catalog.timestamptz
    AND p_time OPERATOR(pg_catalog.<=) NULLIF(pg_catalog.current_setting('public.local_sample_batch_max_time',true),'')::pg_catalog.timestamptz,false)
  ELSE false
 END
$$;

CREATE FUNCTION public.begin_local_sample_append_batch(p_collection_id text,p_record_id text,p_min_time timestamptz,p_max_time timestamptz)
RETURNS boolean LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, public AS $$
DECLARE collection_deleted bigint; collection_mounted boolean;
BEGIN
 PERFORM public.end_local_sample_append_batch();
 IF NOT public.fleet_sample_batch_owner() OR NOT EXISTS(SELECT 1 FROM pg_roles WHERE rolname=session_user AND rolsuper) THEN RETURN false; END IF;
 IF current_setting('transaction_isolation')<>'read committed' THEN RETURN false; END IF;
 IF COALESCE(p_collection_id,'')='' OR COALESCE(p_record_id,'')=''
  OR p_min_time IS NULL OR p_max_time IS NULL OR p_min_time>p_max_time
  OR p_min_time<=TIMESTAMPTZ 'epoch' OR p_max_time>TIMESTAMPTZ '9999-12-31 23:59:59.999+00' THEN
  RETURN false;
 END IF;
 -- SECURITY DEFINER must not turn a caller's RLS-filtered view into a bypass.
 -- Inspect the actual trusted login, not this function's effective owner.
 IF EXISTS(SELECT 1 FROM pg_class c CROSS JOIN pg_roles r WHERE r.rolname=session_user
  AND c.oid IN ('public.uns_meta'::regclass,'public.uns_sample'::regclass,'public.uns_record'::regclass,
   'public.uns_storage_policy'::regclass,'public.uns_storage_inbound_collection'::regclass,
   'public.uns_edge_sample_retention_delivery'::regclass)
  AND c.relrowsecurity AND NOT(r.rolsuper OR r.rolbypassrls OR(c.relowner=r.oid AND NOT c.relforcerowsecurity))) THEN
  RETURN false;
 END IF;
 IF NOT has_table_privilege(session_user,'public.uns_meta','SELECT')
  OR NOT has_table_privilege(session_user,'public.uns_record','SELECT')
  OR NOT has_table_privilege(session_user,'public.uns_storage_policy','SELECT')
  OR NOT has_table_privilege(session_user,'public.uns_storage_inbound_collection','SELECT')
  OR NOT has_table_privilege(session_user,'public.uns_edge_sample_retention_delivery','SELECT') THEN
  RETURN false;
 END IF;
 IF NOT pg_try_advisory_xact_lock_shared(814206108) THEN RETURN false; END IF;
 -- The application may already own the Record lock. Do not wait in the
 -- reverse order against a sweeper holding the exclusive Collection fence.
 IF NOT pg_try_advisory_xact_lock_shared(hashtextextended(p_collection_id,814206121)) THEN RETURN false; END IF;
 IF NOT pg_try_advisory_xact_lock(hashtextextended(p_collection_id||'/'||p_record_id,814206109)) THEN RETURN false; END IF;
 -- Without ONLY this also freezes existing descendants' trigger definitions.
 LOCK TABLE public.uns_sample IN ROW EXCLUSIVE MODE;
 IF NOT public.fleet_replica_sample_append_available() THEN RETURN false; END IF;
 SELECT deleted_at,mount_id IS NOT NULL INTO collection_deleted,collection_mounted
 FROM public.uns_meta WHERE kind='collection' AND id=p_collection_id;
 IF collection_deleted IS DISTINCT FROM 0 OR collection_mounted THEN RETURN false; END IF;
 -- Match the ordinary 086 INSERT reference/routing decision. source_id must
 -- be NULL in the per-row scope predicate, so no Source lookup is omitted.
 IF(CASE WHEN EXISTS(SELECT 1 FROM public.uns_storage_policy WHERE id='edge' AND center_id<>''
   AND(scope_mode='all' OR collection_ids @> jsonb_build_array(p_collection_id)))
  THEN COALESCE(current_setting('public.collection_storage_write',true),'')<>p_collection_id
   AND NOT EXISTS(SELECT 1 FROM public.uns_storage_inbound_collection WHERE target_collection_id=p_collection_id)
  ELSE false END) THEN RETURN false; END IF;
 PERFORM 1 FROM public.uns_record WHERE collection_id=p_collection_id AND id=p_record_id AND deleted_at IS NULL FOR KEY SHARE;
 IF NOT FOUND THEN RETURN false; END IF;
 -- This fresh statement runs after the collection fence under READ COMMITTED.
 -- Any tombstone uses the ordinary suppression path instead of granting replay.
 IF EXISTS(SELECT 1 FROM public.uns_edge_sample_retention_delivery WHERE collection_id=p_collection_id
  AND record_id=p_record_id AND sample_time BETWEEN p_min_time AND p_max_time AND removed_at IS NOT NULL) THEN
  RETURN false;
 END IF;
 PERFORM set_config('public.local_sample_batch_record',p_record_id,true);
 PERFORM set_config('public.local_sample_batch_min_time',to_char(p_min_time AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS.US')||'+00',true);
 PERFORM set_config('public.local_sample_batch_max_time',to_char(p_max_time AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS.US')||'+00',true);
 PERFORM set_config('public.local_sample_batch_collection',p_collection_id,true);
 RETURN true;
END
$$;
-- Capability probes are callable by ordinary configured Backend logins. The
-- SECURITY DEFINER body rejects those identities before privileged reads and
-- returns false, letting their ordinary INSERT path retain all original checks.
GRANT EXECUTE ON FUNCTION public.begin_local_sample_append_batch(text,text,timestamptz,timestamptz) TO PUBLIC;
DO $grant_owner$
DECLARE owner_name text;
BEGIN
 SELECT r.rolname INTO owner_name FROM pg_roles r
 WHERE r.oid=(SELECT relowner FROM pg_class WHERE oid='public.uns_meta'::regclass)
  AND r.oid=(SELECT relowner FROM pg_class WHERE oid='public.uns_sample'::regclass);
 IF owner_name IS NOT NULL THEN
  EXECUTE format('GRANT EXECUTE ON FUNCTION public.begin_local_sample_append_batch(text,text,timestamptz,timestamptz) TO %I',owner_name);
  EXECUTE format('GRANT EXECUTE ON FUNCTION public.end_local_sample_append_batch() TO %I',owner_name);
 END IF;
END
$grant_owner$;

-- The ordinary parent trigger remains a final-key AFTER constraint for every
-- out-of-scope row; UPDATE/DELETE and the Fleet scope remain exactly as before.
DROP TRIGGER uns_sample_before_insert ON public.uns_sample;
CREATE TRIGGER uns_sample_before_insert BEFORE INSERT ON public.uns_sample FOR EACH ROW
WHEN(NOT(public.fleet_replica_sample_insert_scope(NEW.collection_id,NEW.source_id)
 OR public.local_sample_append_batch_scope(NEW.collection_id,NEW.record_id,NEW.time,NEW.source_id)))
EXECUTE FUNCTION public.check_sample_insert_references();

DROP TRIGGER uns_sample_identity_lock_insert ON public.uns_sample;
CREATE TRIGGER uns_sample_identity_lock_insert BEFORE INSERT ON public.uns_sample FOR EACH ROW
WHEN(NOT(public.fleet_replica_sample_insert_scope(NEW.collection_id,NEW.source_id)
 OR public.local_sample_append_batch_scope(NEW.collection_id,NEW.record_id,NEW.time,NEW.source_id)))
EXECUTE FUNCTION public.lock_data_record_identity();

DROP TRIGGER zz_edge_sample_retention_replay ON public.uns_sample;
CREATE TRIGGER zz_edge_sample_retention_replay BEFORE INSERT ON public.uns_sample FOR EACH ROW
WHEN(NOT(public.fleet_replica_sample_insert_scope(NEW.collection_id,NEW.source_id)
 OR public.local_sample_append_batch_scope(NEW.collection_id,NEW.record_id,NEW.time,NEW.source_id)))
EXECUTE FUNCTION public.prevent_edge_sample_retention_replay();

DROP TRIGGER uns_sample_record_parent_insert ON public.uns_sample;
CREATE CONSTRAINT TRIGGER uns_sample_record_parent_insert AFTER INSERT ON public.uns_sample NOT DEFERRABLE FOR EACH ROW
WHEN(NOT(public.fleet_replica_sample_insert_scope(NEW.collection_id,NEW.source_id)
 OR public.local_sample_append_batch_scope(NEW.collection_id,NEW.record_id,NEW.time,NEW.source_id)))
EXECUTE FUNCTION public.check_sample_record_parent();
