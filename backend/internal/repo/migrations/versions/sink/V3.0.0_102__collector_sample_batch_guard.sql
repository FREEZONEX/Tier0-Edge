-- Trusted collectors may validate immutable Sample keys as one set. The scope
-- is enabled only inside the SECURITY DEFINER flush, never by a caller GUC.
CREATE FUNCTION public.collector_sample_batch_scope(p_collection text,p_source text) RETURNS boolean LANGUAGE sql STABLE AS $$
 SELECT CASE
  WHEN p_source IS NOT NULL OR COALESCE(current_setting('public.collector_sample_active',true),'')<>'on'
   OR COALESCE(p_collection=NULLIF(current_setting('public.collector_sample_collection',true),''),false)=false THEN false
  WHEN NOT(COALESCE(current_setting('role',true),'none')='none' OR current_setting('role',true)=session_user::text) THEN false
  ELSE session_user::text=current_user::text AND current_setting('is_superuser')='on'
 END
$$;

DROP TRIGGER uns_sample_before_insert ON public.uns_sample;
CREATE TRIGGER uns_sample_before_insert BEFORE INSERT ON public.uns_sample FOR EACH ROW
WHEN(NOT(public.fleet_replica_sample_insert_scope(NEW.collection_id,NEW.source_id) OR public.local_sample_append_batch_scope(NEW.collection_id,NEW.record_id,NEW.time,NEW.source_id) OR public.collector_sample_batch_scope(NEW.collection_id,NEW.source_id)))
EXECUTE FUNCTION public.check_sample_insert_references();
DROP TRIGGER uns_sample_identity_lock_insert ON public.uns_sample;
CREATE TRIGGER uns_sample_identity_lock_insert BEFORE INSERT ON public.uns_sample FOR EACH ROW
WHEN(NOT(public.fleet_replica_sample_insert_scope(NEW.collection_id,NEW.source_id) OR public.local_sample_append_batch_scope(NEW.collection_id,NEW.record_id,NEW.time,NEW.source_id) OR public.collector_sample_batch_scope(NEW.collection_id,NEW.source_id)))
EXECUTE FUNCTION public.lock_data_record_identity();
DROP TRIGGER zz_edge_sample_retention_replay ON public.uns_sample;
CREATE TRIGGER zz_edge_sample_retention_replay BEFORE INSERT ON public.uns_sample FOR EACH ROW
WHEN(NOT(public.fleet_replica_sample_insert_scope(NEW.collection_id,NEW.source_id) OR public.local_sample_append_batch_scope(NEW.collection_id,NEW.record_id,NEW.time,NEW.source_id) OR public.collector_sample_batch_scope(NEW.collection_id,NEW.source_id)))
EXECUTE FUNCTION public.prevent_edge_sample_retention_replay();
DROP TRIGGER uns_sample_record_parent_insert ON public.uns_sample;
CREATE CONSTRAINT TRIGGER uns_sample_record_parent_insert AFTER INSERT ON public.uns_sample NOT DEFERRABLE FOR EACH ROW
WHEN(NOT(public.fleet_replica_sample_insert_scope(NEW.collection_id,NEW.source_id) OR public.local_sample_append_batch_scope(NEW.collection_id,NEW.record_id,NEW.time,NEW.source_id) OR public.collector_sample_batch_scope(NEW.collection_id,NEW.source_id)))
EXECUTE FUNCTION public.check_sample_record_parent();

CREATE FUNCTION public.collector_sample_batch_begin(cid text,items jsonb) RETURNS boolean LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,public AS $$
DECLARE expected integer; actual integer; lock_key bigint; bad boolean; collection_deleted bigint; collection_mounted boolean;
BEGIN
 PERFORM set_config('public.collector_sample_active','',true); PERFORM set_config('public.collector_sample_collection','',true);
 IF NOT public.fleet_sample_batch_owner() OR NOT EXISTS(SELECT 1 FROM pg_roles WHERE rolname=session_user AND rolsuper)
  OR current_setting('transaction_isolation')<>'read committed' OR current_setting('session_replication_role')<>'origin'
  OR COALESCE(cid,'')='' OR jsonb_typeof(items)<>'array' OR jsonb_array_length(items)<1 OR jsonb_array_length(items)>1024 THEN RETURN false; END IF;
 IF NOT has_table_privilege(session_user,'public.uns_meta','SELECT') OR NOT has_table_privilege(session_user,'public.uns_record','SELECT')
  OR NOT has_table_privilege(session_user,'public.uns_storage_policy','SELECT') OR NOT has_table_privilege(session_user,'public.uns_storage_inbound_collection','SELECT')
  OR NOT has_table_privilege(session_user,'public.uns_edge_sample_retention_delivery','SELECT') THEN RETURN false; END IF;
 IF EXISTS(SELECT 1 FROM pg_class c CROSS JOIN pg_roles r WHERE r.rolname=session_user AND c.oid IN ('public.uns_meta'::regclass,'public.uns_sample'::regclass,'public.uns_record'::regclass,'public.uns_storage_policy'::regclass,'public.uns_storage_inbound_collection'::regclass,'public.uns_edge_sample_retention_delivery'::regclass) AND c.relrowsecurity AND NOT(r.rolsuper OR r.rolbypassrls OR(c.relowner=r.oid AND NOT c.relforcerowsecurity))) THEN RETURN false; END IF;
 IF NOT pg_try_advisory_xact_lock_shared(814206108) OR NOT pg_try_advisory_xact_lock_shared(hashtextextended(cid,814206121)) THEN RETURN false; END IF;
 LOCK TABLE public.uns_sample IN ROW EXCLUSIVE MODE;
 IF EXISTS(WITH RECURSIVE relations(oid) AS (SELECT 'public.uns_sample'::regclass::oid UNION ALL SELECT i.inhrelid FROM pg_inherits i JOIN relations r ON i.inhparent=r.oid)
  SELECT 1 FROM pg_trigger t JOIN relations r ON r.oid=t.tgrelid WHERE NOT t.tgisinternal AND t.tgenabled<>'D' AND (t.tgtype & 4)=4 AND NOT (
   (t.tgname='aa_sync_mount_readonly_insert' AND t.tgfoid='public.sync_mount_write_guard()'::regprocedure) OR
   (t.tgname='uns_sample_identity_lock_insert' AND t.tgfoid='public.lock_data_record_identity()'::regprocedure) OR
   (t.tgname='uns_sample_before_insert' AND t.tgfoid='public.check_sample_insert_references()'::regprocedure) OR
   (t.tgname='zz_edge_sample_retention_replay' AND t.tgfoid='public.prevent_edge_sample_retention_replay()'::regprocedure) OR
   (t.tgname='uns_sample_record_parent_insert' AND t.tgfoid='public.check_sample_record_parent()'::regprocedure) OR
   (t.tgname='uns_sample_metadata_lock' AND t.tgfoid='public.lock_record_constraints()'::regprocedure) OR
   (t.tgname='ts_insert_blocker' AND t.tgfoid=to_regprocedure('_timescaledb_functions.insert_blocker()') AND EXISTS(SELECT 1 FROM pg_depend d JOIN pg_extension e ON e.oid=d.refobjid WHERE d.classid='pg_proc'::regclass AND d.objid=t.tgfoid AND d.refclassid='pg_extension'::regclass AND d.deptype='e' AND e.extname='timescaledb')))) THEN RETURN false; END IF;
 SELECT deleted_at,mount_id IS NOT NULL INTO collection_deleted,collection_mounted FROM public.uns_meta WHERE kind='collection' AND id=cid;
 IF collection_deleted IS DISTINCT FROM 0 OR collection_mounted THEN RETURN false; END IF;
 IF EXISTS(SELECT 1 FROM public.uns_storage_policy WHERE id='edge' AND center_id<>'' AND(scope_mode='all' OR collection_ids @> jsonb_build_array(cid)))
  AND COALESCE(current_setting('public.collection_storage_write',true),'')<>cid AND NOT EXISTS(SELECT 1 FROM public.uns_storage_inbound_collection WHERE target_collection_id=cid) THEN RETURN false; END IF;
 IF to_regclass('pg_temp.collector_sample_keys') IS NULL THEN CREATE TEMP TABLE collector_sample_keys(record_id text NOT NULL,sample_time timestamptz NOT NULL,PRIMARY KEY(record_id,sample_time)) ON COMMIT DELETE ROWS; END IF;
 TRUNCATE pg_temp.collector_sample_keys;
 INSERT INTO pg_temp.collector_sample_keys SELECT DISTINCT id,TIMESTAMPTZ 'epoch'+ms*interval '1 millisecond' FROM jsonb_to_recordset(items) AS x(id text,ms bigint);
 IF EXISTS(SELECT 1 FROM pg_temp.collector_sample_keys WHERE record_id='' OR length(record_id)>128 OR sample_time<=TIMESTAMPTZ 'epoch' OR sample_time>TIMESTAMPTZ '9999-12-31 23:59:59.999+00') THEN RETURN false; END IF;
 FOR lock_key IN SELECT DISTINCT hashtextextended(cid||'/'||record_id,814206109) FROM pg_temp.collector_sample_keys ORDER BY 1 LOOP
  IF NOT pg_try_advisory_xact_lock(lock_key) THEN RETURN false; END IF;
 END LOOP;
 SELECT count(DISTINCT record_id) INTO expected FROM pg_temp.collector_sample_keys;
 SELECT count(*) INTO actual FROM (SELECT r.id FROM public.uns_record r JOIN (SELECT DISTINCT record_id FROM pg_temp.collector_sample_keys) k ON k.record_id=r.id WHERE r.collection_id=cid AND r.deleted_at IS NULL FOR KEY SHARE OF r) locked;
 IF expected<>actual THEN RETURN false; END IF;
 SELECT EXISTS(SELECT 1 FROM public.uns_edge_sample_retention_delivery d JOIN pg_temp.collector_sample_keys k ON d.record_id=k.record_id AND d.sample_time=k.sample_time WHERE d.collection_id=cid AND d.removed_at IS NOT NULL) INTO bad;
 IF bad THEN RETURN false; END IF;
 PERFORM set_config('public.collector_sample_collection',cid,true);
 RETURN true;
END $$;

-- Stage rows are copied by the pinned connection, checked against the exact
-- key set, then inserted with RETURNING. Transition tables are not evidence.
CREATE FUNCTION public.collector_sample_batch_flush(cid text) RETURNS TABLE(out_record_id text,out_sample_time timestamptz) LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,public AS $$
BEGIN
 IF NOT public.fleet_sample_batch_owner() OR NOT EXISTS(SELECT 1 FROM pg_roles WHERE rolname=session_user AND rolsuper)
  OR COALESCE(current_setting('public.collector_sample_collection',true),'')<>cid
  OR to_regclass('pg_temp.collector_sample_stage') IS NULL OR to_regclass('pg_temp.collector_sample_keys') IS NULL THEN
  RAISE EXCEPTION 'collector scope not prepared' USING ERRCODE='42501';
 END IF;
 IF EXISTS(SELECT 1 FROM pg_temp.collector_sample_stage s LEFT JOIN pg_temp.collector_sample_keys k ON k.record_id=s.record_id AND k.sample_time=s.time
  WHERE s.collection_id IS DISTINCT FROM cid OR s.source_id IS NOT NULL OR k.record_id IS NULL)
  OR EXISTS(SELECT 1 FROM pg_temp.collector_sample_keys k WHERE NOT EXISTS(SELECT 1 FROM pg_temp.collector_sample_stage s WHERE s.record_id=k.record_id AND s.time=k.sample_time)) THEN
  RAISE EXCEPTION 'collector stage differs from checked keys' USING ERRCODE='23514';
 END IF;
 IF to_regclass('pg_temp.collector_sample_result') IS NULL THEN CREATE TEMP TABLE collector_sample_result(record_id text NOT NULL,sample_time timestamptz NOT NULL,source_id text) ON COMMIT DELETE ROWS; END IF;
 TRUNCATE pg_temp.collector_sample_result;
 PERFORM set_config('public.collector_sample_active','on',true);
 WITH inserted AS (
  INSERT INTO public.uns_sample(binding_id,source_id,stream_id,epoch,seq,producer_id,collection_id,record_id,time,received_at,data,quality,edge_storage_binding_id)
  SELECT s.binding_id,s.source_id,s.stream_id,s.epoch,s.seq,s.producer_id,s.collection_id,s.record_id,s.time,s.received_at,s.data,s.quality,s.edge_storage_binding_id
  FROM pg_temp.collector_sample_stage s ORDER BY s.ordinal
  ON CONFLICT(collection_id,record_id,time) DO NOTHING RETURNING record_id,time,source_id
 ) INSERT INTO pg_temp.collector_sample_result SELECT * FROM inserted;
 IF EXISTS(SELECT 1 FROM pg_temp.collector_sample_result r LEFT JOIN pg_temp.collector_sample_keys k ON k.record_id=r.record_id AND k.sample_time=r.sample_time WHERE k.record_id IS NULL OR r.source_id IS NOT NULL) THEN
  RAISE EXCEPTION 'collector returned an unchecked Sample' USING ERRCODE='23514';
 END IF;
 PERFORM set_config('public.collector_sample_active','',true);
 PERFORM set_config('public.collector_sample_collection','',true);
 RETURN QUERY SELECT r.record_id,r.sample_time FROM pg_temp.collector_sample_result r;
END $$;

REVOKE ALL ON FUNCTION public.collector_sample_batch_begin(text,jsonb) FROM PUBLIC;
REVOKE ALL ON FUNCTION public.collector_sample_batch_flush(text) FROM PUBLIC;
DO $grant_collector_batch_owner$
DECLARE owner_name text;
BEGIN
 SELECT r.rolname INTO owner_name FROM pg_catalog.pg_roles r
  WHERE r.oid=(SELECT relowner FROM pg_catalog.pg_class WHERE oid='public.uns_meta'::regclass)
   AND r.oid=(SELECT relowner FROM pg_catalog.pg_class WHERE oid='public.uns_sample'::regclass);
 IF owner_name IS NOT NULL THEN
  EXECUTE format('GRANT EXECUTE ON FUNCTION public.collector_sample_batch_begin(text,jsonb), public.collector_sample_batch_flush(text) TO %I',owner_name);
 END IF;
END;
$grant_collector_batch_owner$;
