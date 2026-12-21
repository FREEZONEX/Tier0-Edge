-- A replicated Sample is an already committed Edge fact. Its receiving Record
-- may arrive later; ordinary local writers retain the original parent contract.
SET LOCAL lock_timeout = '10s';
SELECT pg_advisory_xact_lock(814206108);
LOCK TABLE public.uns_sample IN ACCESS EXCLUSIVE MODE;

CREATE TABLE public.uns_collection_sample_batch_receipt (
    node_id text NOT NULL,
    target_collection_id text NOT NULL,
    source_collection_id text NOT NULL,
    batch_id text NOT NULL,
    payload_hash text NOT NULL,
    item_count integer NOT NULL CHECK (item_count > 0),
    failures jsonb NOT NULL DEFAULT '[]'::jsonb CHECK (jsonb_typeof(failures) = 'array'),
    committed_at bigint NOT NULL DEFAULT floor(extract(epoch FROM statement_timestamp())*1000)::bigint CHECK (committed_at > 0),
    notifications jsonb,
    PRIMARY KEY (node_id, target_collection_id, batch_id)
);
CREATE INDEX uns_collection_sample_batch_notifications_pending
ON public.uns_collection_sample_batch_receipt(committed_at) WHERE notifications IS NOT NULL;
REVOKE ALL ON public.uns_collection_sample_batch_receipt FROM PUBLIC;
ALTER TABLE public.uns_collection_sample_batch_receipt ENABLE ROW LEVEL SECURITY;

-- A custom GUC is not an authorization credential. Match the 086 trusted login
-- rule, including rejecting postgres SET ROLE <untrusted role>. This public
-- predicate exposes no business data and is also used in trigger WHEN clauses.
CREATE FUNCTION public.fleet_replica_sample_insert_scope(p_collection_id text,p_source_id text)
RETURNS boolean LANGUAGE sql STABLE AS $$
 SELECT CASE
  WHEN p_source_id IS NOT NULL OR NOT COALESCE(p_collection_id OPERATOR(pg_catalog.=)
       NULLIF(pg_catalog.current_setting('public.fleet_replica_sample_collection',true),''),false) THEN false
  WHEN NOT (COALESCE(pg_catalog.current_setting('role',true),'none') OPERATOR(pg_catalog.=) 'none'
       OR pg_catalog.current_setting('role',true) OPERATOR(pg_catalog.=) session_user::text) THEN false
  WHEN session_user::text OPERATOR(pg_catalog.=) current_user::text
       AND pg_catalog.current_setting('is_superuser') OPERATOR(pg_catalog.=) 'on' THEN true
  ELSE public.fleet_sample_batch_owner()
 END
$$;

-- The scoped batch checks the same immutable Collection and source values once.
-- Keep the existing reference function on every ordinary write.
DROP TRIGGER uns_sample_before_insert ON public.uns_sample;
CREATE TRIGGER uns_sample_before_insert BEFORE INSERT ON public.uns_sample
FOR EACH ROW WHEN (NOT public.fleet_replica_sample_insert_scope(NEW.collection_id,NEW.source_id))
EXECUTE FUNCTION public.check_sample_insert_references();

-- Capability discovery is advisory; begin repeats this check after freezing
-- the trigger set in its own transaction. Only the trusted login may use it.
CREATE FUNCTION public.fleet_replica_sample_append_available()
RETURNS boolean LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path = pg_catalog, public AS $$
BEGIN
 IF NOT public.fleet_sample_batch_owner() THEN RETURN false; END IF;
 -- A batch tombstone read must observe a sweeper which committed before our
 -- shared Collection fence was acquired, not an older transaction snapshot.
 IF current_setting('transaction_isolation') NOT IN ('read committed','read uncommitted') THEN RETURN false; END IF;
 -- Unknown BEFORE ROW code could rewrite a key after an optimized guard ran.
 -- Refuse the optimized path for the entire transaction instead of silently
 -- trusting a modified key. Include existing Timescale chunks, not just root.
 RETURN NOT EXISTS (
  WITH RECURSIVE relations(oid) AS (
   SELECT 'public.uns_sample'::regclass::oid
   UNION ALL SELECT i.inhrelid FROM pg_inherits i JOIN relations r ON i.inhparent=r.oid
  )
  SELECT 1 FROM pg_trigger t JOIN relations r ON r.oid=t.tgrelid
  WHERE NOT t.tgisinternal AND t.tgenabled<>'D' AND (t.tgtype & 7)=7
   AND NOT (
    (t.tgname='aa_sync_mount_readonly_insert' AND t.tgfoid='public.sync_mount_write_guard()'::regprocedure)
    OR (t.tgname='uns_sample_identity_lock_insert' AND t.tgfoid='public.lock_data_record_identity()'::regprocedure)
    OR (t.tgname='uns_sample_before_insert' AND t.tgfoid='public.check_sample_insert_references()'::regprocedure)
    OR (t.tgname='zz_edge_sample_retention_replay' AND t.tgfoid='public.prevent_edge_sample_retention_replay()'::regprocedure)
    -- Timescale installs its own root insert blocker. Accept only this exact
    -- vendor function when PostgreSQL records it as a Timescale extension
    -- member, not merely a user-created function with the same spelling.
    OR (t.tgname='ts_insert_blocker'
        AND t.tgfoid=to_regprocedure('_timescaledb_functions.insert_blocker()')
        AND EXISTS (SELECT 1 FROM pg_depend d JOIN pg_extension e ON e.oid=d.refobjid
          WHERE d.classid='pg_proc'::regclass AND d.objid=t.tgfoid
            AND d.refclassid='pg_extension'::regclass AND d.deptype='e' AND e.extname='timescaledb'))
   )
 );
END
$$;

CREATE FUNCTION public.begin_fleet_replica_sample_insert(p_collection_id text,p_node_id text)
RETURNS boolean LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, public AS $$
BEGIN
 PERFORM set_config('public.fleet_replica_sample_collection','',true);
 IF NOT public.fleet_sample_batch_owner() THEN RETURN false; END IF;
 PERFORM pg_advisory_xact_lock_shared(814206108);
 -- Collection-level shared/exclusive coordination replaces the per-row
 -- tombstone lookup only for trusted replica inserts. The enabled retention
 -- sweeper takes the exclusive counterpart before deleting/marking removed.
 PERFORM pg_advisory_xact_lock_shared(hashtextextended(p_collection_id,814206121));
 -- Freeze the root trigger set between the capability check and COPY.
 LOCK TABLE public.uns_sample IN ROW EXCLUSIVE MODE;
 PERFORM 1 FROM public.uns_meta m JOIN public.uns_storage_inbound_collection i
  ON i.target_collection_id=m.id
  WHERE m.kind='collection' AND m.id=p_collection_id AND m.deleted_at=0 AND m.mount_id IS NULL
    AND (m.origin_node_id='' OR m.origin_node_id=p_node_id) AND i.node_id=p_node_id
  FOR SHARE OF i;
 IF NOT FOUND THEN
  RAISE EXCEPTION 'Fleet replica Sample append requires a live local inbound Collection'
   USING ERRCODE='42501';
 END IF;
 IF NOT public.fleet_replica_sample_append_available() THEN RETURN false; END IF;
 -- The second setting reuses only 086's immutable Collection/reference cache.
 -- The receiver checks final-key tombstones set-wise under the shared fence.
 PERFORM set_config('public.fleet_replica_sample_collection',p_collection_id,true);
 PERFORM set_config('public.fleet_sample_collection',p_collection_id,true);
 RETURN true;
END
$$;
REVOKE ALL ON FUNCTION public.begin_fleet_replica_sample_insert(text,text) FROM PUBLIC;
DO $grant_owner$
DECLARE owner_name text;
BEGIN
 SELECT r.rolname INTO owner_name FROM pg_roles r
  WHERE r.oid=(SELECT relowner FROM pg_class WHERE oid='public.uns_meta'::regclass)
    AND r.oid=(SELECT relowner FROM pg_class WHERE oid='public.uns_sample'::regclass);
 IF owner_name IS NOT NULL THEN
  EXECUTE format('GRANT EXECUTE ON FUNCTION public.begin_fleet_replica_sample_insert(text,text) TO %I',owner_name);
 END IF;
END
$grant_owner$;

-- Keep ordinary FK behavior on the final NEW key, after all BEFORE triggers.
-- SECURITY DEFINER matches an FK's ability to check a parent hidden by RLS or
-- lacking caller SELECT privileges; it never grants read access to that parent.
CREATE FUNCTION public.check_sample_record_parent() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, public AS $$
BEGIN
 IF TG_OP='INSERT' AND public.fleet_replica_sample_insert_scope(NEW.collection_id,NEW.source_id) THEN
  RETURN NEW;
 END IF;
 PERFORM pg_advisory_xact_lock_shared(814206108);
 IF NOT pg_try_advisory_xact_lock(hashtextextended(NEW.collection_id||'/'||NEW.record_id,814206109)) THEN
  RAISE EXCEPTION 'UNS record identity is busy; retry the complete transaction' USING ERRCODE='55P03';
 END IF;
 PERFORM 1 FROM public.uns_record WHERE collection_id=NEW.collection_id AND id=NEW.record_id FOR KEY SHARE;
 IF NOT FOUND THEN
  RAISE EXCEPTION 'Sample references a missing Record' USING ERRCODE='23503', CONSTRAINT='uns_sample_record_parent';
 END IF;
 RETURN NEW;
END
$$;
REVOKE ALL ON FUNCTION public.check_sample_record_parent() FROM PUBLIC;
CREATE CONSTRAINT TRIGGER uns_sample_record_parent_insert
AFTER INSERT ON public.uns_sample NOT DEFERRABLE
FOR EACH ROW WHEN (NOT public.fleet_replica_sample_insert_scope(NEW.collection_id,NEW.source_id))
EXECUTE FUNCTION public.check_sample_record_parent();
CREATE CONSTRAINT TRIGGER uns_sample_record_parent_update
AFTER UPDATE ON public.uns_sample NOT DEFERRABLE
FOR EACH ROW EXECUTE FUNCTION public.check_sample_record_parent();

-- DELETE/key changes need the old FK's reverse protection even against an
-- orphan-capable replica INSERT which takes no per-parent lock. Try rather
-- than wait when upgrading the metadata gate: SQL DML may already hold tuple
-- locks. A busy caller retries its complete transaction without an inversion.
CREATE FUNCTION public.protect_sample_record_parent() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, public AS $$
BEGIN
 IF TG_OP='UPDATE' AND (NEW.collection_id,NEW.id) IS NOT DISTINCT FROM (OLD.collection_id,OLD.id) THEN
  RETURN NEW;
 END IF;
 -- A SQL guard cannot use PostgreSQL RI's private cross-snapshot visibility.
 -- Refuse a destructive operation on an older transaction snapshot rather
 -- than miss replica Samples committed after that snapshot was established.
 IF current_setting('transaction_isolation') NOT IN ('read committed','read uncommitted') THEN
  RAISE EXCEPTION 'Record DELETE/key changes require READ COMMITTED Sample reference checks'
   USING ERRCODE='0A000', HINT='Retry the operation in a READ COMMITTED transaction.';
 END IF;
 IF NOT pg_try_advisory_xact_lock(814206108) THEN
  RAISE EXCEPTION 'UNS Sample reference gate is busy; retry the complete transaction' USING ERRCODE='55P03';
 END IF;
 IF EXISTS (SELECT 1 FROM public.uns_sample WHERE collection_id=OLD.collection_id AND record_id=OLD.id) THEN
  RAISE EXCEPTION 'Record has retained Samples' USING ERRCODE='23503', CONSTRAINT='uns_sample_record_parent';
 END IF;
 IF TG_OP='DELETE' THEN RETURN OLD; END IF;
 RETURN NEW;
END
$$;
REVOKE ALL ON FUNCTION public.protect_sample_record_parent() FROM PUBLIC;
CREATE TRIGGER zz_uns_record_sample_parent BEFORE DELETE OR UPDATE OF collection_id,id
ON public.uns_record FOR EACH ROW EXECUTE FUNCTION public.protect_sample_record_parent();

-- TRUNCATE does not fire DELETE triggers. Keep it from becoming a way for an
-- ordinary writer to evade the removed FK's reverse reference protection.
CREATE FUNCTION public.protect_sample_record_truncate() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, public AS $$
BEGIN
 IF current_setting('transaction_isolation') NOT IN ('read committed','read uncommitted') THEN
  RAISE EXCEPTION 'Record TRUNCATE requires READ COMMITTED Sample reference checks'
   USING ERRCODE='0A000', HINT='Retry the operation in a READ COMMITTED transaction.';
 END IF;
 IF NOT pg_try_advisory_xact_lock(814206108) THEN
  RAISE EXCEPTION 'UNS Sample reference gate is busy; retry the complete transaction' USING ERRCODE='55P03';
 END IF;
 IF EXISTS (SELECT 1 FROM public.uns_sample) THEN
  RAISE EXCEPTION 'Records have retained Samples' USING ERRCODE='23503', CONSTRAINT='uns_sample_record_parent';
 END IF;
 RETURN NULL;
END
$$;
REVOKE ALL ON FUNCTION public.protect_sample_record_truncate() FROM PUBLIC;
CREATE TRIGGER uns_record_sample_truncate BEFORE TRUNCATE ON public.uns_record
FOR EACH STATEMENT EXECUTE FUNCTION public.protect_sample_record_truncate();

-- Split INSERT so the trusted COPY does not even invoke the heavyweight
-- per-parent identity function. Sample UPDATE/DELETE and all Record DML retain
-- the existing exclusive identity lock; no shared-to-exclusive upgrade exists.
DROP TRIGGER uns_sample_identity_lock ON public.uns_sample;
CREATE TRIGGER uns_sample_identity_lock BEFORE UPDATE OR DELETE ON public.uns_sample
FOR EACH ROW EXECUTE FUNCTION public.lock_data_record_identity();
CREATE TRIGGER uns_sample_identity_lock_insert BEFORE INSERT ON public.uns_sample
FOR EACH ROW WHEN (NOT public.fleet_replica_sample_insert_scope(NEW.collection_id,NEW.source_id))
EXECUTE FUNCTION public.lock_data_record_identity();

DROP TRIGGER zz_edge_sample_retention_replay ON public.uns_sample;
CREATE TRIGGER zz_edge_sample_retention_replay BEFORE INSERT ON public.uns_sample
FOR EACH ROW WHEN (NOT public.fleet_replica_sample_insert_scope(NEW.collection_id,NEW.source_id))
EXECUTE FUNCTION public.prevent_edge_sample_retention_replay();

-- Match by referenced relation AND ordered column names, never by an assumed
-- generated constraint name. Root DROP handles normal PG and Timescale's
-- propagated constraints; the second pass covers any remaining independent
-- descendant FK and never removes a constraint to another table/key.
DO $drop_record_fk$
DECLARE fk record;
BEGIN
 FOR fk IN
  WITH RECURSIVE relations(oid,depth) AS (
   SELECT 'public.uns_sample'::regclass::oid,0
   UNION ALL SELECT i.inhrelid,r.depth+1 FROM pg_inherits i JOIN relations r ON i.inhparent=r.oid
  )
  SELECT c.oid,c.conrelid,c.conname,r.depth FROM pg_constraint c JOIN relations r ON r.oid=c.conrelid
  WHERE c.contype='f' AND c.confrelid='public.uns_record'::regclass
   AND (SELECT array_agg(a.attname::text ORDER BY k.position)
        FROM unnest(c.conkey) WITH ORDINALITY k(attnum,position)
        JOIN pg_attribute a ON a.attrelid=c.conrelid AND a.attnum=k.attnum)=ARRAY['collection_id','record_id']::text[]
   AND (SELECT array_agg(a.attname::text ORDER BY k.position)
        FROM unnest(c.confkey) WITH ORDINALITY k(attnum,position)
        JOIN pg_attribute a ON a.attrelid=c.confrelid AND a.attnum=k.attnum)=ARRAY['collection_id','id']::text[]
  ORDER BY r.depth,c.oid
 LOOP
  IF EXISTS (SELECT 1 FROM pg_constraint WHERE oid=fk.oid) THEN
   EXECUTE format('ALTER TABLE %s DROP CONSTRAINT %I',fk.conrelid::regclass,fk.conname);
  END IF;
 END LOOP;
END
$drop_record_fk$;

-- An orphan Sample must still prevent physical Collection purge. Archive keeps
-- the existing Record rules; retained source data continues to protect Source.
CREATE OR REPLACE FUNCTION public.protect_metadata_data_references() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, public AS $$
BEGIN
 IF OLD.kind NOT IN ('source','collection') THEN
  IF TG_OP='UPDATE' THEN RETURN NEW; END IF;
  RETURN OLD;
 END IF;
 IF TG_OP='UPDATE' AND (OLD.deleted_at<>0 OR NEW.deleted_at=0) THEN RETURN NEW; END IF;
 IF TG_OP='DELETE' AND OLD.kind='collection'
    AND current_setting('transaction_isolation') NOT IN ('read committed','read uncommitted') THEN
  RAISE EXCEPTION 'Collection DELETE requires READ COMMITTED Sample reference checks'
   USING ERRCODE='0A000', HINT='Retry the operation in a READ COMMITTED transaction.';
 END IF;
 PERFORM pg_advisory_xact_lock(814206108);
 IF OLD.kind='collection' AND (
   EXISTS(SELECT 1 FROM public.uns_record WHERE collection_id=OLD.id AND (TG_OP='DELETE' OR deleted_at IS NULL))
   OR (TG_OP='DELETE' AND EXISTS(SELECT 1 FROM public.uns_sample WHERE collection_id=OLD.id))) THEN
  RAISE EXCEPTION 'collection has retained data' USING ERRCODE='23503';
 END IF;
 IF OLD.kind='source' AND (EXISTS(SELECT 1 FROM public.uns_record WHERE source_id=OLD.id) OR
   EXISTS(SELECT 1 FROM public.uns_sample WHERE source_id=OLD.id)) THEN
  RAISE EXCEPTION 'source has retained data' USING ERRCODE='23503';
 END IF;
 IF TG_OP='UPDATE' THEN RETURN NEW; END IF;
 RETURN OLD;
END
$$;
