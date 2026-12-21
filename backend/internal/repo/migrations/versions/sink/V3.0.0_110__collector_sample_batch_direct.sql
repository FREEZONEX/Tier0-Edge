-- Validate and insert collector Sample batches directly from the wire JSON.
-- Reusing session temp tables with DELETE keeps the heap and indexes growing
-- without an implicit vacuum, so each later batch scans and spills an ever
-- larger temporary relation. The single function keeps the same metadata gate,
-- key validation, Record locks and trigger scope while avoiding temp storage.

CREATE OR REPLACE FUNCTION public.collector_sample_batch_insert(
 p_collection text,p_binding text,rows jsonb)
RETURNS TABLE(out_handled boolean,out_record_id text,out_sample_time timestamptz,out_binding_id text,out_generation text)
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,public AS $$
DECLARE
 total integer; valid_count integer; expected integer; actual integer; lock_key bigint; bad boolean;
 collection_deleted bigint; collection_mounted boolean;
BEGIN
 PERFORM set_config('public.collector_sample_active','',true);
 PERFORM set_config('public.collector_sample_collection','',true);
 IF NOT public.fleet_sample_batch_owner() OR NOT EXISTS(SELECT 1 FROM pg_roles WHERE rolname=session_user AND rolsuper)
  OR current_setting('transaction_isolation')<>'read committed' OR current_setting('session_replication_role')<>'origin'
  OR COALESCE(p_collection,'')='' OR jsonb_typeof(rows)<>'array'
  OR jsonb_array_length(rows)<1 OR jsonb_array_length(rows)>1024 THEN
  RETURN QUERY SELECT false,NULL::text,NULL::timestamptz,NULL::text,NULL::text;
  RETURN;
 END IF;
 IF NOT has_table_privilege(session_user,'public.uns_meta','SELECT') OR NOT has_table_privilege(session_user,'public.uns_record','SELECT')
  OR NOT has_table_privilege(session_user,'public.uns_storage_policy','SELECT') OR NOT has_table_privilege(session_user,'public.uns_storage_inbound_collection','SELECT')
  OR NOT has_table_privilege(session_user,'public.uns_edge_sample_retention_delivery','SELECT') THEN
  RETURN QUERY SELECT false,NULL::text,NULL::timestamptz,NULL::text,NULL::text;
  RETURN;
 END IF;
 IF EXISTS(SELECT 1 FROM pg_class c CROSS JOIN pg_roles r WHERE r.rolname=session_user AND c.oid IN ('public.uns_meta'::regclass,'public.uns_sample'::regclass,'public.uns_record'::regclass,'public.uns_storage_policy'::regclass,'public.uns_storage_inbound_collection'::regclass,'public.uns_edge_sample_retention_delivery'::regclass) AND c.relrowsecurity AND NOT(r.rolsuper OR r.rolbypassrls OR(c.relowner=r.oid AND NOT c.relforcerowsecurity))) THEN
  RETURN QUERY SELECT false,NULL::text,NULL::timestamptz,NULL::text,NULL::text;
  RETURN;
 END IF;
 IF NOT pg_try_advisory_xact_lock_shared(814206108) OR NOT pg_try_advisory_xact_lock_shared(hashtextextended(p_collection,814206121)) THEN
  RETURN QUERY SELECT false,NULL::text,NULL::timestamptz,NULL::text,NULL::text;
  RETURN;
 END IF;
 LOCK TABLE public.uns_sample IN ROW EXCLUSIVE MODE;
 IF EXISTS(WITH RECURSIVE relations(oid) AS (SELECT 'public.uns_sample'::regclass::oid UNION ALL SELECT i.inhrelid FROM pg_inherits i JOIN relations r ON i.inhparent=r.oid)
  SELECT 1 FROM pg_trigger t JOIN relations r ON r.oid=t.tgrelid WHERE NOT t.tgisinternal AND t.tgenabled<>'D' AND (t.tgtype & 4)=4 AND NOT (
   (t.tgname='aa_sync_mount_readonly_insert' AND t.tgfoid='public.sync_mount_write_guard()'::regprocedure) OR
   (t.tgname='uns_sample_identity_lock_insert' AND t.tgfoid='public.lock_data_record_identity()'::regprocedure) OR
   (t.tgname='uns_sample_before_insert' AND t.tgfoid='public.check_sample_insert_references()'::regprocedure) OR
   (t.tgname='zz_edge_sample_retention_replay' AND t.tgfoid='public.prevent_edge_sample_retention_replay()'::regprocedure) OR
   (t.tgname='uns_sample_record_parent_insert' AND t.tgfoid='public.check_sample_record_parent()'::regprocedure) OR
   (t.tgname='uns_sample_metadata_lock' AND t.tgfoid='public.lock_record_constraints()'::regprocedure) OR
   (t.tgname='ts_insert_blocker' AND t.tgfoid=to_regprocedure('_timescaledb_functions.insert_blocker()') AND EXISTS(SELECT 1 FROM pg_depend d JOIN pg_extension e ON e.oid=d.refobjid WHERE d.classid='pg_proc'::regclass AND d.objid=t.tgfoid AND d.refclassid='pg_extension'::regclass AND d.deptype='e' AND e.extname='timescaledb')))) THEN
  RETURN QUERY SELECT false,NULL::text,NULL::timestamptz,NULL::text,NULL::text;
  RETURN;
 END IF;
 SELECT deleted_at,mount_id IS NOT NULL INTO collection_deleted,collection_mounted FROM public.uns_meta WHERE kind='collection' AND id=p_collection;
 IF collection_deleted IS DISTINCT FROM 0 OR collection_mounted THEN
  RETURN QUERY SELECT false,NULL::text,NULL::timestamptz,NULL::text,NULL::text;
  RETURN;
 END IF;
 IF EXISTS(SELECT 1 FROM public.uns_storage_policy WHERE id='edge' AND center_id<>'' AND(scope_mode='all' OR collection_ids @> jsonb_build_array(p_collection)))
  AND COALESCE(current_setting('public.collection_storage_write',true),'')<>p_collection AND NOT EXISTS(SELECT 1 FROM public.uns_storage_inbound_collection WHERE target_collection_id=p_collection) THEN
  RETURN QUERY SELECT false,NULL::text,NULL::timestamptz,NULL::text,NULL::text;
  RETURN;
 END IF;
 SELECT count(*),count(*) FILTER(WHERE is_object AND id IS NOT NULL AND id<>'' AND char_length(id)<=128
   AND ms IS NOT NULL AND ms>0 AND ms<=253402300799999 AND collection_id=p_collection
   AND sample_time IS NOT NULL AND sample_time=TIMESTAMPTZ 'epoch'+ms*interval '1 millisecond'
   AND received_at IS NOT NULL AND source_id IS NULL AND data IS NOT NULL AND jsonb_typeof(data)='object')
  INTO total,valid_count
 FROM (
  SELECT jsonb_typeof(x.value)='object' AS is_object,x.value->>'id' AS id,
   CASE WHEN jsonb_typeof(x.value->'ms')='number' THEN (x.value->>'ms')::bigint END AS ms,
   x.value->>'collectionId' AS collection_id,
   CASE WHEN jsonb_typeof(x.value->'time')='string' THEN (x.value->>'time')::timestamptz END AS sample_time,
   CASE WHEN jsonb_typeof(x.value->'receivedAt')='string' THEN (x.value->>'receivedAt')::timestamptz END AS received_at,
   x.value->'sourceId' AS source_id,x.value->'data' AS data
  FROM jsonb_array_elements(rows) WITH ORDINALITY AS x(value,ordinality)
 ) incoming;
 IF total<>jsonb_array_length(rows) OR total<>valid_count THEN
  RETURN QUERY SELECT false,NULL::text,NULL::timestamptz,NULL::text,NULL::text;
  RETURN;
 END IF;
 FOR lock_key IN SELECT DISTINCT hashtextextended(p_collection||'/'||(x.value->>'id'),814206109) FROM jsonb_array_elements(rows) x ORDER BY 1 LOOP
  IF NOT pg_try_advisory_xact_lock(lock_key) THEN
   RETURN QUERY SELECT false,NULL::text,NULL::timestamptz,NULL::text,NULL::text;
   RETURN;
  END IF;
 END LOOP;
 SELECT count(DISTINCT x.value->>'id') INTO expected FROM jsonb_array_elements(rows) x;
 SELECT count(*) INTO actual FROM (
  SELECT r.id FROM public.uns_record r JOIN (SELECT DISTINCT x.value->>'id' AS id FROM jsonb_array_elements(rows) x) k ON k.id=r.id
  WHERE r.collection_id=p_collection AND r.deleted_at IS NULL FOR KEY SHARE OF r
 ) locked;
 IF expected<>actual THEN
  RETURN QUERY SELECT false,NULL::text,NULL::timestamptz,NULL::text,NULL::text;
  RETURN;
 END IF;
 SELECT EXISTS(
  SELECT 1 FROM public.uns_edge_sample_retention_delivery d
  JOIN (SELECT DISTINCT x.value->>'id' AS record_id,TIMESTAMPTZ 'epoch'+((x.value->>'ms')::bigint)*interval '1 millisecond' AS sample_time
        FROM jsonb_array_elements(rows) x) k ON d.record_id=k.record_id AND d.sample_time=k.sample_time
  WHERE d.collection_id=p_collection AND d.removed_at IS NOT NULL
 ) INTO bad;
 IF bad THEN
  RETURN QUERY SELECT false,NULL::text,NULL::timestamptz,NULL::text,NULL::text;
  RETURN;
 END IF;
 PERFORM set_config('public.collector_sample_collection',p_collection,true);
 PERFORM set_config('public.collector_sample_active','on',true);
 RETURN QUERY
 WITH inserted AS (
  INSERT INTO public.uns_sample(binding_id,source_id,stream_id,epoch,seq,producer_id,collection_id,record_id,time,received_at,data,quality,edge_storage_binding_id)
  SELECT COALESCE(x.value->>'bindingId',''),NULL,COALESCE(x.value->>'streamId',''),COALESCE(x.value->>'epoch',''),
   COALESCE((x.value->>'seq')::bigint,0),COALESCE(x.value->>'producerId',''),p_collection,x.value->>'id',
   (x.value->>'time')::timestamptz,(x.value->>'receivedAt')::timestamptz,x.value->'data',COALESCE(x.value->>'quality',''),
   NULLIF(p_binding,'')::uuid
  FROM jsonb_array_elements(rows) WITH ORDINALITY AS x(value,ordinality)
  ORDER BY x.ordinality
  ON CONFLICT(collection_id,record_id,time) DO NOTHING
  RETURNING record_id,time,edge_storage_binding_id,edge_retention_generation
 ), result_rows AS (
  SELECT true AS handled,record_id::text AS record_id,time AS sample_time,edge_storage_binding_id::text AS binding_id,edge_retention_generation::text AS generation
  FROM inserted
  UNION ALL
  SELECT true,NULL::text,NULL::timestamptz,NULL::text,NULL::text WHERE NOT EXISTS(SELECT 1 FROM inserted)
 ), reset AS MATERIALIZED (
  SELECT set_config('public.collector_sample_active','',true),set_config('public.collector_sample_collection','',true)
  FROM result_rows LIMIT 1
 )
 SELECT r.handled,r.record_id::text,r.sample_time,r.binding_id::text,r.generation::text
 FROM result_rows r CROSS JOIN reset;
END $$;

REVOKE ALL ON FUNCTION public.collector_sample_batch_insert(text,text,jsonb) FROM PUBLIC;
DO $grant_collector_batch_owner$
DECLARE owner_name text;
BEGIN
 SELECT r.rolname INTO owner_name FROM pg_catalog.pg_roles r
  WHERE r.oid=(SELECT relowner FROM pg_catalog.pg_class WHERE oid='public.uns_meta'::regclass)
   AND r.oid=(SELECT relowner FROM pg_catalog.pg_class WHERE oid='public.uns_sample'::regclass);
 IF owner_name IS NOT NULL THEN
  EXECUTE format('GRANT EXECUTE ON FUNCTION public.collector_sample_batch_insert(text,text,jsonb) TO %I',owner_name);
 END IF;
END;
$grant_collector_batch_owner$;
