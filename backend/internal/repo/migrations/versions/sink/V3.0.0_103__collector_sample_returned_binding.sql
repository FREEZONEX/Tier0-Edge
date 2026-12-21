SET LOCAL lock_timeout = '10s';

CREATE OR REPLACE FUNCTION public.collector_sample_batch_flush(cid text) RETURNS TABLE(out_record_id text,out_sample_time timestamptz) LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,public AS $$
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
 IF to_regclass('pg_temp.collector_sample_result_v2') IS NULL THEN CREATE TEMP TABLE collector_sample_result_v2(record_id text NOT NULL,sample_time timestamptz NOT NULL,source_id text,binding_id uuid,generation xid8) ON COMMIT DELETE ROWS; END IF;
 TRUNCATE pg_temp.collector_sample_result_v2;
 PERFORM set_config('public.collector_sample_active','on',true);
 WITH inserted AS (
  INSERT INTO public.uns_sample(binding_id,source_id,stream_id,epoch,seq,producer_id,collection_id,record_id,time,received_at,data,quality,edge_storage_binding_id)
  SELECT s.binding_id,s.source_id,s.stream_id,s.epoch,s.seq,s.producer_id,s.collection_id,s.record_id,s.time,s.received_at,s.data,s.quality,s.edge_storage_binding_id
  FROM pg_temp.collector_sample_stage s ORDER BY s.ordinal
  ON CONFLICT(collection_id,record_id,time) DO NOTHING RETURNING record_id,time,source_id,edge_storage_binding_id,edge_retention_generation
 ) INSERT INTO pg_temp.collector_sample_result_v2 SELECT * FROM inserted;
 IF EXISTS(SELECT 1 FROM pg_temp.collector_sample_result_v2 r LEFT JOIN pg_temp.collector_sample_keys k ON k.record_id=r.record_id AND k.sample_time=r.sample_time WHERE k.record_id IS NULL OR r.source_id IS NOT NULL) THEN
  RAISE EXCEPTION 'collector returned an unchecked Sample' USING ERRCODE='23514';
 END IF;
 PERFORM set_config('public.collector_sample_active','',true);
 PERFORM set_config('public.collector_sample_collection','',true);
 RETURN QUERY SELECT r.record_id,r.sample_time FROM pg_temp.collector_sample_result_v2 r;
END $$;
