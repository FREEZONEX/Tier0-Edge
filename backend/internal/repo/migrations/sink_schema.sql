DO $$
BEGIN
    CREATE EXTENSION IF NOT EXISTS timescaledb CASCADE;
EXCEPTION WHEN OTHERS THEN
    RAISE NOTICE 'timescaledb extension is not available, use plain PostgreSQL tables: %', SQLERRM;
END
$$;

DO $$
BEGIN
    CREATE EXTENSION IF NOT EXISTS pg_stat_statements;
EXCEPTION WHEN OTHERS THEN
    RAISE NOTICE 'pg_stat_statements extension is not available: %', SQLERRM;
END
$$;


-- Program execution ownership depends on the versioned uns_stream_run table.
-- V3.0.0_012 installs uns_stream_execution_owner and uns_stream_run_owner after
-- V2.2.7_005 on both fresh installs and upgrades; these are runtime-only tables.
-- V3.0.0_013 adds the partial pending-Run index for bounded retirement scans.
-- V3.0.0_014 adds bounded output-recovery scheduling to the Run association.
-- V3.0.0_015 installs private Checkpoint/commit receipt/metadata Outbox/history
-- tables, lifecycle fields and the forward Meta-task cutover on fresh installs
-- and upgrades. V3.0.0_016 protects those tables, not business Sample rows.
-- V3.0.0_070 switches the history writer to minute counters and incident groups.
-- V3.0.0_073 installs private frozen collector batch receipts and their minute writer.
-- V3.0.0_074 provides temporary parts for batches with large Topic fan-out.
-- Runtime table DDL is versioned after its existing Run/Task dependencies.
-- Store.Migrate applies runtime ACLs after versioned migrations create the helper.

-- V3.0.0_075 adds personal native_app_work after the historical uns_meta primary key migration.
-- Atlas metadata: source + source_state share an ID; acquisition Streams live inside source, script Streams are independent.
CREATE TABLE IF NOT EXISTS public.uns_meta (
    id VARCHAR(256) NOT NULL,
    kind VARCHAR(32) NOT NULL CHECK (kind IN ('directory', 'topic', 'collection', 'source', 'stream', 'source_state', 'source_plan', 'source_version', 'app', 'subscription', 'task', 'index_state', 'control')),
    data JSONB NOT NULL CHECK (jsonb_typeof(data) = 'object'),
    revision BIGINT NOT NULL DEFAULT 1 CHECK (revision > 0),
    created_at BIGINT NOT NULL,
    updated_at BIGINT NOT NULL,
    deleted_at BIGINT NOT NULL DEFAULT 0,
    mount_id TEXT,
    source_kind VARCHAR(32) GENERATED ALWAYS AS (CASE WHEN kind='source_state' THEN 'source' END) STORED,
    PRIMARY KEY (kind,id),
    FOREIGN KEY (source_kind,id) REFERENCES public.uns_meta(kind,id)
);
CREATE UNIQUE INDEX IF NOT EXISTS uk_uns_meta_active_name
    ON public.uns_meta ((CASE WHEN kind = 'collection' THEN 'collection' ELSE 'namespace' END),
                     (COALESCE(data->>'parentId', '')), (lower(data->>'name')))
    WHERE deleted_at = 0 AND kind IN ('directory','collection');
CREATE INDEX IF NOT EXISTS idx_uns_meta_parent ON public.uns_meta ((data->>'parentId')) WHERE deleted_at = 0;
-- V3.0.0_006 adds the column on upgrades and installs the write guards.
ALTER TABLE public.uns_meta ADD COLUMN IF NOT EXISTS mount_id TEXT;
CREATE INDEX IF NOT EXISTS idx_uns_meta_mount ON public.uns_meta(mount_id,kind,id) WHERE mount_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_uns_meta_task_status_time ON public.uns_meta
    ((data->>'type'), (data->'payload'->>'status'), created_at, id)
    WHERE kind = 'task';
CREATE INDEX IF NOT EXISTS idx_uns_control_owner ON public.uns_meta
    ((data->'binding'->>'streamId')) WHERE kind='control';
-- Append-only revision snapshots for UNS metadata objects (directory, topic, collection).
CREATE TABLE IF NOT EXISTS public.uns_meta_revision (
    kind VARCHAR(32) NOT NULL CHECK (kind IN ('directory', 'topic', 'collection')),
    meta_id VARCHAR(256) NOT NULL,
    revision BIGINT NOT NULL CHECK (revision > 0),
    action VARCHAR(32) NOT NULL CHECK (action IN ('create', 'update', 'archive', 'restore', 'rollback', 'schema_replace', 'backfill')),
    deleted_at BIGINT NOT NULL DEFAULT 0,
    document JSONB NOT NULL CHECK (jsonb_typeof(document) = 'object'),
    summary JSONB NOT NULL DEFAULT '{}'::jsonb,
    operator_id VARCHAR(128) NOT NULL DEFAULT '',
    operator_name VARCHAR(128) NOT NULL DEFAULT '',
    change_reason VARCHAR(512) NOT NULL DEFAULT '',
    created_at BIGINT NOT NULL CHECK (created_at >= 0),
    PRIMARY KEY (kind, meta_id, revision)
);
CREATE INDEX IF NOT EXISTS idx_uns_meta_revision_lookup
    ON public.uns_meta_revision (kind, meta_id, revision DESC);

-- Immutable Source revision summaries. V3.0.0_066 installs transactional capture
-- and integrity guards. Configuration and credential material are never stored.
CREATE TABLE IF NOT EXISTS public.uns_source_revision (
 source_id varchar(256) NOT NULL,
 revision bigint NOT NULL CHECK (revision>0),
 protocol varchar(32) NOT NULL,
 origin varchar(32) NOT NULL CHECK (origin IN ('create','mutation','backfill_current')),
 created_at bigint NOT NULL CHECK (created_at>=0),
 format_version integer NOT NULL DEFAULT 1 CHECK (format_version>0),
 fingerprint char(64) NOT NULL CHECK (fingerprint ~ '^[0-9a-f]{64}$'),
 digest char(64) NOT NULL CHECK (digest ~ '^[0-9a-f]{64}$'),
 PRIMARY KEY(source_id,revision)
);
-- Per manual operation reservation: stable references and a request digest only.
-- Never duplicate script code, business bodies or credentials here.
CREATE TABLE IF NOT EXISTS public.uns_control_invocation (
    identity CHAR(64) PRIMARY KEY,
    message_id CHAR(64) NOT NULL UNIQUE,
    control_code VARCHAR(128) NOT NULL,
    request_hash CHAR(64) NOT NULL,
    stream_id BIGINT NOT NULL CHECK (stream_id>0),
    version_id BIGINT NOT NULL CHECK (version_id>0),
    entry_id VARCHAR(128) NOT NULL,
    contract_version VARCHAR(128) NOT NULL,
    created_at BIGINT NOT NULL
);
CREATE TABLE IF NOT EXISTS public.uns_record (
    collection_id VARCHAR(128) NOT NULL,
    collection_kind VARCHAR(32) NOT NULL DEFAULT 'collection' CHECK (collection_kind='collection'),
    source_kind VARCHAR(32) NOT NULL DEFAULT 'source' CHECK (source_kind='source'),
    source_id VARCHAR(128),
    id VARCHAR(128) NOT NULL,
    data JSONB NOT NULL CHECK (jsonb_typeof(data) = 'object' AND NOT (data ?| ARRAY['_id','_meta'])),
    revision BIGINT NOT NULL DEFAULT 1 CHECK (revision > 0),
    realtime_instance UUID DEFAULT gen_random_uuid(),
    created_at BIGINT NOT NULL,
    updated_at BIGINT NOT NULL,
    source_time TIMESTAMPTZ,
    deleted_at TIMESTAMPTZ,
    lock_token_hash BYTEA,
    lock_principal VARCHAR(256),
    lock_label VARCHAR(64),
    lock_expires_at TIMESTAMPTZ,
    lock_fence BIGINT NOT NULL DEFAULT 0,
    lock_since TIMESTAMPTZ,
    PRIMARY KEY(collection_id,id),
    FOREIGN KEY (collection_kind,collection_id) REFERENCES public.uns_meta(kind,id),
    FOREIGN KEY (source_kind,source_id) REFERENCES public.uns_meta(kind,id)
);
ALTER TABLE public.uns_record ADD COLUMN IF NOT EXISTS deleted_at TIMESTAMPTZ;
CREATE TABLE IF NOT EXISTS public.uns_sample (
    collection_id VARCHAR(128) NOT NULL,
    record_id VARCHAR(128) NOT NULL,
    id VARCHAR(128) NOT NULL,
    binding_id VARCHAR(128) NOT NULL DEFAULT '',
    time TIMESTAMPTZ(3) NOT NULL,
    received_at TIMESTAMPTZ(3) NOT NULL DEFAULT now(),
    quality VARCHAR(64) NOT NULL DEFAULT '',
    data JSONB NOT NULL CHECK (jsonb_typeof(data) = 'object' AND NOT (data ?| ARRAY['_id','_meta'])),
    PRIMARY KEY (collection_id, record_id, id),
    FOREIGN KEY (collection_id, record_id) REFERENCES public.uns_record(collection_id, id)
);

-- Stream 的可靠性辅助数据与目标数据使用同一个 UNS 事务。
-- 这不是控制配置库与 UNS 数据库之间的跨库事务。
CREATE TABLE IF NOT EXISTS public.stream_receipt (
    receipt_id text PRIMARY KEY,
    stream_id bigint NOT NULL,
    version_id bigint NOT NULL,
    topic_id bigint NOT NULL,
    completed_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS public."uns_timeserial" (
    "_id" int8 NOT NULL,
    "_timestamp" timestamptz(3) NOT NULL DEFAULT now(),
    "_quality" int8 DEFAULT 0,
    "double_1" float8 NULL,
    PRIMARY KEY ("_id", "_timestamp")
);

DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM information_schema.columns
        WHERE table_schema = 'public'
          AND table_name = 'uns_timeserial'
          AND column_name = 'timeStamp'
    ) AND NOT EXISTS (
        SELECT 1 FROM information_schema.columns
        WHERE table_schema = 'public'
          AND table_name = 'uns_timeserial'
          AND column_name = '_timestamp'
    ) THEN
        ALTER TABLE public."uns_timeserial" RENAME COLUMN "timeStamp" TO "_timestamp";
    END IF;

    IF EXISTS (
        SELECT 1 FROM information_schema.columns
        WHERE table_schema = 'public'
          AND table_name = 'uns_timeserial'
          AND column_name = 'quality'
    ) AND NOT EXISTS (
        SELECT 1 FROM information_schema.columns
        WHERE table_schema = 'public'
          AND table_name = 'uns_timeserial'
          AND column_name = '_quality'
    ) THEN
        ALTER TABLE public."uns_timeserial" RENAME COLUMN "quality" TO "_quality";
    END IF;
END
$$;

DO $$
DECLARE
    qualified_table text;
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'timescaledb') THEN
        RETURN;
    END IF;

    qualified_table := format('%I.%I', 'public', 'uns_timeserial');

    EXECUTE format(
        'SELECT create_hypertable(%L, %L, partitioning_column => %L, number_partitions => 4, chunk_time_interval => %L::interval, if_not_exists => TRUE)',
        qualified_table,
        '_timestamp',
        '_id',
        '7 days'
    );

    EXECUTE format(
        'ALTER TABLE %s SET (timescaledb.compress, timescaledb.compress_segmentby = %L, timescaledb.compress_orderby = %L)',
        qualified_table,
        '_id',
        '"_timestamp" DESC'
    );

    IF NOT EXISTS (
        SELECT 1
        FROM timescaledb_information.jobs
        WHERE hypertable_schema = 'public'
          AND hypertable_name = 'uns_timeserial'
          AND proc_name = 'policy_retention'
    ) THEN
        PERFORM add_retention_policy(qualified_table, INTERVAL '10 years');
    END IF;

    IF NOT EXISTS (
        SELECT 1
        FROM timescaledb_information.jobs
        WHERE hypertable_schema = 'public'
          AND hypertable_name = 'uns_timeserial'
          AND proc_name = 'policy_compression'
    ) THEN
        PERFORM add_compression_policy(
            qualified_table,
            compress_after => INTERVAL '7 days',
            schedule_interval => INTERVAL '1 day'
        );
    END IF;
END
$$;

CREATE INDEX IF NOT EXISTS idx_uns_record_source ON public.uns_record(source_id) WHERE source_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_uns_record_updated ON public.uns_record(collection_id,updated_at DESC) WHERE deleted_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_uns_record_lease ON public.uns_record(collection_id,lock_principal,lock_expires_at) WHERE lock_expires_at IS NOT NULL;
-- Fleet payloads share the acquisition checkpoint / Collection transaction DB.
SELECT pg_advisory_xact_lock(814206108);

CREATE TABLE IF NOT EXISTS uns_storage_queue_budget (
 budget_id TEXT PRIMARY KEY, max_events BIGINT NOT NULL CHECK(max_events>0),
 max_deliveries BIGINT NOT NULL CHECK(max_deliveries>0), max_bytes BIGINT NOT NULL CHECK(max_bytes>0)
);
REVOKE ALL ON public.uns_storage_queue_budget FROM PUBLIC;
ALTER TABLE public.uns_storage_queue_budget ENABLE ROW LEVEL SECURITY;
CREATE TABLE IF NOT EXISTS public.uns_collection_storage_outbox (
 id bigserial PRIMARY KEY,event_id varchar(64) NOT NULL UNIQUE,event_type varchar(128) NOT NULL,
 aggregate_type varchar(64) NOT NULL DEFAULT '',aggregate_id varchar(128) NOT NULL DEFAULT '',payload jsonb NOT NULL,
 status varchar(32) NOT NULL DEFAULT 'pending',attempts integer NOT NULL DEFAULT 0,next_retry_time bigint NOT NULL DEFAULT 0,
 last_error text NOT NULL DEFAULT '',locked_by varchar(128) NOT NULL DEFAULT '',locked_until_time bigint NOT NULL DEFAULT 0,
 created_time timestamptz NOT NULL DEFAULT now(),updated_time timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS uns_collection_storage_pending ON public.uns_collection_storage_outbox(next_retry_time,id) WHERE status='pending';
ALTER TABLE public.uns_collection_storage_outbox ADD COLUMN IF NOT EXISTS blocking_scope varchar(16) NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS collection_storage_rejected_parent
    ON public.uns_collection_storage_outbox ((payload #>> '{policy,centerId}'), (payload #>> '{policy,targetCollectionId}'),
        (payload #>> '{policy,collectionId}'), (payload #>> '{value,recordId}'), id)
    WHERE status IN ('rejected','blocked') AND blocking_scope<>'';
CREATE INDEX IF NOT EXISTS collection_storage_parked_sample
    ON public.uns_collection_storage_outbox ((payload #>> '{policy,collectionId}'), (payload #>> '{value,recordId}'))
    WHERE status IN ('rejected','blocked') AND event_type='collection.storage.deliver';
CREATE INDEX IF NOT EXISTS idx_stream_cloud_output_run ON public.uns_collection_storage_outbox((payload->>'runId'),id) WHERE event_type='stream.cloud-output.deliver';
CREATE TABLE IF NOT EXISTS public.uns_collection_storage_receipt (
 event_id text PRIMARY KEY,payload_hash text NOT NULL,committed_at bigint NOT NULL,
 sample_collection_id varchar(128),sample_record_id varchar(128),sample_time timestamptz(3),
 CONSTRAINT uns_collection_storage_receipt_sample_key_complete
  CHECK (num_nonnulls(sample_collection_id,sample_record_id,sample_time) IN (0,3))
);
REVOKE ALL ON public.uns_collection_storage_outbox,public.uns_collection_storage_receipt FROM PUBLIC;
ALTER TABLE public.uns_collection_storage_outbox ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.uns_collection_storage_receipt ENABLE ROW LEVEL SECURITY;

SELECT pg_advisory_xact_lock(814206108);
CREATE TABLE IF NOT EXISTS public.uns_storage_policy (
 id varchar(16) PRIMARY KEY,
 destination_mode text CHECK(destination_mode IN ('local','center','both')),
 destination_revision bigint,
 center_id text,
 destination_updated_at bigint,
 scope_mode varchar(16) CHECK(scope_mode IN ('all','selected')),
 collection_ids jsonb,
 scope_revision bigint,
 upload_mode text CHECK(upload_mode IN ('immediate','periodic')),
 flush_interval_ms bigint,
 upload_revision bigint CHECK(upload_revision > 0),
 upload_effective_at_ms bigint,
 CHECK (num_nonnulls(destination_mode, destination_revision, center_id, destination_updated_at) IN (0,4)),
 CHECK (num_nonnulls(scope_mode, collection_ids, scope_revision) IN (0,3)),
 CHECK (num_nonnulls(upload_mode, upload_revision, upload_effective_at_ms) IN (0,3)),
 CHECK (id='edge' OR (destination_mode IS NULL AND upload_mode IS NULL)),
 CHECK ((COALESCE(upload_mode, 'immediate')='immediate' AND flush_interval_ms IS NULL) OR
        (upload_mode IS NOT NULL AND upload_mode='periodic' AND flush_interval_ms IS NOT NULL AND flush_interval_ms BETWEEN 1000 AND 3600000))
);
REVOKE ALL ON public.uns_storage_policy FROM PUBLIC;
ALTER TABLE public.uns_storage_policy ENABLE ROW LEVEL SECURITY;
CREATE TABLE IF NOT EXISTS public.uns_storage_collection_mapping (
 collection_id text PRIMARY KEY, center_id text NOT NULL, target_collection_id text NOT NULL,
 source_revision bigint NOT NULL DEFAULT 0, target_revision bigint NOT NULL DEFAULT 0,
 last_sync_at bigint NOT NULL DEFAULT 0, last_error text NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS public.uns_storage_inbound_collection (
 node_id text NOT NULL, collection_id text NOT NULL, target_collection_id text NOT NULL UNIQUE,
 source_revision bigint NOT NULL, target_revision bigint NOT NULL, source_hash text NOT NULL,
 PRIMARY KEY(node_id,collection_id)
);
REVOKE ALL ON public.uns_storage_collection_mapping,public.uns_storage_inbound_collection FROM PUBLIC;
ALTER TABLE public.uns_storage_collection_mapping ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.uns_storage_inbound_collection ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.uns_storage_collection_mapping ADD COLUMN IF NOT EXISTS last_attempt_at bigint NOT NULL DEFAULT 0;
SELECT pg_advisory_xact_lock(814206108);
ALTER TABLE public.uns_meta ADD COLUMN IF NOT EXISTS origin_node_id text NOT NULL DEFAULT '';
UPDATE public.uns_meta m SET origin_node_id=i.node_id FROM public.uns_storage_inbound_collection i
 WHERE m.kind='collection' AND m.id=i.target_collection_id AND m.origin_node_id='';
DROP INDEX IF EXISTS public.uk_uns_meta_active_name;
CREATE UNIQUE INDEX uk_uns_meta_active_name ON public.uns_meta
 ((CASE WHEN kind IN ('directory','topic') THEN 'namespace' ELSE kind END),
 (CASE WHEN kind='collection' THEN COALESCE(mount_id,NULLIF(origin_node_id,''),'') ELSE '' END),
 (CASE WHEN mount_id IS NOT NULL OR (kind='collection' AND origin_node_id<>'') THEN id ELSE '' END),
 COALESCE(data->>'parentId',''),lower(data->>'name'))
 WHERE deleted_at=0 AND kind IN ('directory','topic','collection','source');

-- The historical storage migrations will create the legacy tables and
-- replace this initial function. Migration 071 relies on the sample trigger.
-- Once installed, leave both the function and the trigger definitions to
-- their versioned migrations so a restart cannot restore the old routing.
DO $bootstrap_storage_guard$
BEGIN
 IF to_regprocedure('public.uns_collection_storage_guard()') IS NULL THEN
  CREATE FUNCTION public.uns_collection_storage_guard() RETURNS trigger LANGUAGE plpgsql AS $guard$
  BEGIN
   IF TG_OP='DELETE' THEN RETURN OLD; ELSE RETURN NEW; END IF;
  END $guard$;
 END IF;
 IF NOT EXISTS (SELECT FROM pg_trigger WHERE tgrelid='public.uns_record'::regclass AND tgname='uns_collection_storage_record') THEN
  CREATE TRIGGER uns_collection_storage_record BEFORE INSERT OR UPDATE OR DELETE ON public.uns_record
   FOR EACH ROW EXECUTE FUNCTION public.uns_collection_storage_guard();
 END IF;
 IF NOT EXISTS (SELECT FROM pg_trigger WHERE tgrelid='public.uns_sample'::regclass AND tgname='uns_collection_storage_sample') THEN
  CREATE TRIGGER uns_collection_storage_sample BEFORE INSERT OR UPDATE OR DELETE ON public.uns_sample
   FOR EACH ROW EXECUTE FUNCTION public.uns_collection_storage_guard();
 END IF;
END $bootstrap_storage_guard$;

-- First valid EDI content observations, independent of cloud delivery/processing.
CREATE TABLE IF NOT EXISTS public.source_edi_content_identity (
    source_id bigint NOT NULL,
    selection_id varchar(63) NOT NULL,
    identity_sha256 char(64) NOT NULL,
    content_sha256 char(64) NOT NULL,
    observed_at bigint NOT NULL,
    PRIMARY KEY (source_id, selection_id, identity_sha256),
    CHECK (identity_sha256 ~ '^[0-9a-f]{64}$'),
    CHECK (content_sha256 ~ '^[0-9a-f]{64}$')
);
REVOKE ALL ON public.source_edi_content_identity FROM PUBLIC;
ALTER TABLE public.source_edi_content_identity ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.uns_collection_storage_outbox ADD COLUMN IF NOT EXISTS release_at_ms bigint NOT NULL DEFAULT 0;
ALTER TABLE public.uns_collection_storage_outbox ADD COLUMN IF NOT EXISTS upload_policy_revision bigint;

CREATE TABLE IF NOT EXISTS public.uns_stream_release_intent (
    identity text PRIMARY KEY,
    digest text NOT NULL,
    stream_id bigint NOT NULL,
    version_id bigint NOT NULL,
    staged_revision bigint NOT NULL,
    staged_at bigint NOT NULL,
    activated_revision bigint NOT NULL DEFAULT 0,
    activated_at bigint NOT NULL DEFAULT 0,
    UNIQUE (stream_id, staged_revision)
);

-- The program runtime tables are installed by versioned migration V2.2.7_005
-- after this baseline. Rollout input provenance and binding/sample tables are
-- therefore owned by V3.0.0_060 and V3.0.0_061. Keep those applied migration
-- files immutable: their checksums are verified before every startup.

-- Versioned migration 073 installs the lifecycle triggers for these per-release observations.
CREATE TABLE IF NOT EXISTS public.uns_stream_opcua_acquisition (
    stream_id bigint NOT NULL, version_id bigint NOT NULL, entry_id text NOT NULL,
    source_id bigint NOT NULL, config_revision bigint NOT NULL, observation jsonb NOT NULL,
    PRIMARY KEY (stream_id, version_id, entry_id, source_id)
);
REVOKE ALL ON TABLE public.uns_stream_opcua_acquisition FROM PUBLIC;
ALTER TABLE public.uns_stream_opcua_acquisition ENABLE ROW LEVEL SECURITY;

-- Business roles are created by versioned migration 053 on fresh installs.
-- An absent historical assignment time remains unknown, never upgrade time.
ALTER TABLE IF EXISTS workspace_business_role
    ADD COLUMN IF NOT EXISTS user_granted_at JSONB NOT NULL DEFAULT '{}',
    ADD COLUMN IF NOT EXISTS group_granted_at JSONB NOT NULL DEFAULT '{}';

CREATE TABLE IF NOT EXISTS public.uns_edge_sample_retention_policy (
    singleton boolean PRIMARY KEY CHECK (singleton),
    mode text NOT NULL CHECK (mode IN ('disabled', 'preview', 'enabled')),
    collection_ids jsonb NOT NULL,
    max_age_days integer NOT NULL CHECK (max_age_days BETWEEN 1 AND 35),
    confirmation_grace_seconds integer NOT NULL CHECK (confirmation_grace_seconds BETWEEN 0 AND 604800),
    revision bigint NOT NULL CHECK (revision > 0),
    effective_at_ms bigint NOT NULL,
    adopted boolean NOT NULL,
    row_ttl_adopted boolean NOT NULL DEFAULT false
);

CREATE TABLE IF NOT EXISTS public.uns_edge_sample_retention_delivery (
    event_id text PRIMARY KEY,
    collection_id varchar(128) NOT NULL,
    record_id varchar(128) NOT NULL,
    sample_time timestamptz(3) NOT NULL,
    generation xid8 NOT NULL,
    digest bytea NOT NULL,
    admitted_at timestamptz NOT NULL,
    confirmed_at timestamptz,
    removed_at timestamptz
);
CREATE INDEX IF NOT EXISTS uns_edge_sample_retention_age
    ON public.uns_edge_sample_retention_delivery (collection_id, admitted_at, record_id, sample_time, event_id)
    WHERE confirmed_at IS NOT NULL AND removed_at IS NULL;
CREATE INDEX IF NOT EXISTS uns_edge_sample_retention_identity
    ON public.uns_edge_sample_retention_delivery (collection_id, record_id, sample_time, generation);
CREATE INDEX IF NOT EXISTS uns_edge_sample_retention_removed
    ON public.uns_edge_sample_retention_delivery (collection_id, record_id, sample_time)
    WHERE removed_at IS NOT NULL;
CREATE INDEX IF NOT EXISTS uns_edge_sample_retention_confirmed_time
    ON public.uns_edge_sample_retention_delivery (sample_time, collection_id, record_id)
    WHERE confirmed_at IS NOT NULL AND removed_at IS NULL;
CREATE INDEX IF NOT EXISTS uns_edge_sample_retention_pending_key
    ON public.uns_collection_storage_outbox ((payload #>> '{policy,collectionId}'),
        (COALESCE(CASE WHEN jsonb_typeof(payload #> '{value,recordId}')='string' THEN payload #>> '{value,recordId}' END, '')),
        (COALESCE(CASE WHEN jsonb_typeof(payload #> '{value,time}')='number' THEN payload #> '{value,time}' END, 'null'::jsonb)))
    WHERE status='pending' AND event_type='collection.storage.deliver'
        AND (payload->>'kind'='sample' OR jsonb_typeof(payload #> '{value,sample}')='object');

CREATE TABLE IF NOT EXISTS public.uns_edge_sample_retention_status (
    singleton boolean PRIMARY KEY CHECK (singleton),
    data jsonb NOT NULL
);

REVOKE ALL ON public.uns_edge_sample_retention_policy, public.uns_edge_sample_retention_delivery,
    public.uns_edge_sample_retention_status FROM PUBLIC;
ALTER TABLE public.uns_edge_sample_retention_policy ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.uns_edge_sample_retention_delivery ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.uns_edge_sample_retention_status ENABLE ROW LEVEL SECURITY;

-- Queue overflow recovery stores destination snapshots and identities only.
CREATE TABLE IF NOT EXISTS public.uns_collection_storage_sample_binding (
    id uuid PRIMARY KEY,
    policy jsonb NOT NULL,
    last_scan_at timestamptz NOT NULL DEFAULT 'epoch'
);
CREATE TABLE IF NOT EXISTS public.uns_collection_storage_sample_backfill (
    release_at_ms bigint NOT NULL DEFAULT 0,
    upload_policy_revision bigint,
    binding_id uuid NOT NULL REFERENCES public.uns_collection_storage_sample_binding(id),
    collection_id varchar(128) NOT NULL,
    record_id varchar(128) NOT NULL,
    sample_time timestamptz(3) NOT NULL,
    generation xid8 NOT NULL,
    status varchar(16) NOT NULL DEFAULT 'pending',
    last_error text NOT NULL DEFAULT '',
    registered_at timestamptz NOT NULL DEFAULT statement_timestamp(),
    last_scan_at timestamptz NOT NULL DEFAULT 'epoch',
    PRIMARY KEY(binding_id,collection_id,record_id,sample_time,generation)
);
CREATE INDEX IF NOT EXISTS uns_collection_sample_backfill_pending
    ON public.uns_collection_storage_sample_backfill(binding_id,last_scan_at,sample_time,collection_id,record_id)
    WHERE status='pending';
CREATE TABLE IF NOT EXISTS public.uns_collection_storage_sample_backfill_batch (
    release_at_ms bigint NOT NULL DEFAULT 0,
    upload_policy_revision bigint,
    id bigserial PRIMARY KEY,
    binding_id uuid NOT NULL REFERENCES public.uns_collection_storage_sample_binding(id),
    collection_id varchar(128) NOT NULL,
    generation xid8 NOT NULL,
    identities jsonb NOT NULL CHECK (jsonb_typeof(identities) = 'array' AND jsonb_array_length(identities) > 0),
    status varchar(16) NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'missing', 'oversized')),
    last_error text NOT NULL DEFAULT '',
    registered_at timestamptz NOT NULL DEFAULT statement_timestamp(),
    last_scan_at timestamptz NOT NULL DEFAULT 'epoch'
);
CREATE INDEX IF NOT EXISTS uns_collection_sample_backfill_batch_pending
    ON public.uns_collection_storage_sample_backfill_batch(binding_id, last_scan_at, id)
    WHERE status = 'pending';
CREATE INDEX IF NOT EXISTS uns_collection_sample_backfill_batch_collection
    ON public.uns_collection_storage_sample_backfill_batch(collection_id, id)
    WHERE status = 'pending';
CREATE INDEX IF NOT EXISTS uns_collection_sample_backfill_batch_generation
    ON public.uns_collection_storage_sample_backfill_batch(collection_id, generation);
CREATE OR REPLACE FUNCTION public.collection_storage_record_hash(record_id text) RETURNS bigint
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE AS $$
    SELECT ('x'||substr(md5(record_id),1,16))::bit(64)::bigint
$$;
CREATE OR REPLACE FUNCTION public.collection_batch_record_hashes(identities jsonb) RETURNS bigint[]
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
    WITH members AS MATERIALIZED (
        SELECT value FROM jsonb_array_elements(CASE WHEN jsonb_typeof(identities)='array'
            THEN identities ELSE '[]'::jsonb END)
    ) SELECT CASE WHEN jsonb_typeof(identities) IS DISTINCT FROM 'array'
        OR EXISTS (SELECT 1 FROM members WHERE jsonb_typeof(value->'recordId') IS DISTINCT FROM 'string' OR value->>'recordId'='')
        THEN NULL::bigint[]
        ELSE ARRAY(SELECT DISTINCT public.collection_storage_record_hash(value->>'recordId') FROM members ORDER BY 1) END
$$;
ALTER TABLE public.uns_collection_storage_sample_backfill
    ADD COLUMN IF NOT EXISTS record_hash bigint GENERATED ALWAYS AS (public.collection_storage_record_hash(record_id)) STORED;
CREATE INDEX IF NOT EXISTS uns_collection_sample_backfill_record_hash
    ON public.uns_collection_storage_sample_backfill(collection_id, record_hash, registered_at)
    WHERE status='pending';
ALTER TABLE public.uns_collection_storage_sample_backfill_batch
    ADD COLUMN IF NOT EXISTS record_hashes bigint[] GENERATED ALWAYS AS (public.collection_batch_record_hashes(identities)) STORED;
CREATE INDEX IF NOT EXISTS uns_collection_sample_backfill_batch_record_hashes
    ON public.uns_collection_storage_sample_backfill_batch USING gin(record_hashes)
    WHERE status='pending';
REVOKE ALL ON public.uns_collection_storage_sample_backfill_batch FROM PUBLIC;
ALTER TABLE public.uns_collection_storage_sample_backfill_batch ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.uns_sample ADD COLUMN IF NOT EXISTS edge_storage_binding_id uuid;
CREATE INDEX IF NOT EXISTS uns_sample_storage_backfill
    ON public.uns_sample(edge_storage_binding_id,time,collection_id,record_id)
    WHERE edge_storage_binding_id IS NOT NULL;
REVOKE ALL ON public.uns_collection_storage_sample_binding,public.uns_collection_storage_sample_backfill FROM PUBLIC;
ALTER TABLE public.uns_collection_storage_sample_binding ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.uns_collection_storage_sample_backfill ENABLE ROW LEVEL SECURITY;

CREATE TABLE IF NOT EXISTS public.uns_collection_storage_repair_audit (
 repair_id uuid PRIMARY KEY,root_event_id varchar(64) NOT NULL,event_id varchar(64) NOT NULL,
 operator varchar(128) NOT NULL,reason text NOT NULL,
 prior_status varchar(32) NOT NULL,prior_error text NOT NULL,prior_scope varchar(16) NOT NULL,
 root_scope varchar(16) NOT NULL,payload jsonb NOT NULL,created_time bigint NOT NULL
);
CREATE INDEX IF NOT EXISTS collection_storage_repair_root ON public.uns_collection_storage_repair_audit(root_event_id,created_time);
CREATE INDEX IF NOT EXISTS collection_storage_repair_event ON public.uns_collection_storage_repair_audit(event_id,created_time);
REVOKE ALL ON public.uns_collection_storage_repair_audit FROM PUBLIC;
ALTER TABLE public.uns_collection_storage_repair_audit ENABLE ROW LEVEL SECURITY;

CREATE TABLE IF NOT EXISTS public.uns_collection_storage_window (
    id bigserial PRIMARY KEY,
    window_id uuid NOT NULL UNIQUE,
    collection_id varchar(128) NOT NULL,
    payload jsonb NOT NULL,
    status varchar(16) NOT NULL DEFAULT 'pending',
    attempts integer NOT NULL DEFAULT 0,
    next_retry_time bigint NOT NULL DEFAULT 0,
    last_error text NOT NULL DEFAULT '',
    locked_by varchar(128) NOT NULL DEFAULT '',
    locked_until_time bigint NOT NULL DEFAULT 0,
    created_time timestamptz NOT NULL DEFAULT now(),
    updated_time timestamptz NOT NULL DEFAULT now()
) WITH (fillfactor = 75);
CREATE OR REPLACE FUNCTION public.collection_window_record_hashes(doc jsonb) RETURNS bigint[]
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
    WITH members AS MATERIALIZED (
        SELECT value FROM jsonb_array_elements(CASE WHEN jsonb_typeof(doc->'samples')='array'
            THEN doc->'samples' ELSE '[]'::jsonb END)
    ) SELECT CASE WHEN jsonb_typeof(doc->'samples') IS DISTINCT FROM 'array'
        OR EXISTS (SELECT 1 FROM members WHERE jsonb_typeof(value->'recordId') IS DISTINCT FROM 'string' OR value->>'recordId'='')
        THEN NULL::bigint[]
        ELSE ARRAY(SELECT DISTINCT ('x'||substr(md5(value->>'recordId'),1,16))::bit(64)::bigint FROM members ORDER BY 1) END
$$;
ALTER TABLE public.uns_collection_storage_window ADD COLUMN IF NOT EXISTS sample_record_hashes bigint[];
CREATE OR REPLACE FUNCTION public.set_collection_window_record_hashes() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    NEW.sample_record_hashes := public.collection_window_record_hashes(NEW.payload);
    RETURN NEW;
END;
$$;
DROP TRIGGER IF EXISTS collection_window_record_hashes ON public.uns_collection_storage_window;
CREATE TRIGGER collection_window_record_hashes BEFORE INSERT OR UPDATE OF payload,sample_record_hashes
    ON public.uns_collection_storage_window FOR EACH ROW EXECUTE FUNCTION public.set_collection_window_record_hashes();
ALTER TABLE public.uns_collection_storage_window ADD COLUMN IF NOT EXISTS queued_events bigint NOT NULL DEFAULT 0;
ALTER TABLE public.uns_collection_storage_window ADD COLUMN IF NOT EXISTS queued_bytes bigint NOT NULL DEFAULT 0;
CREATE INDEX IF NOT EXISTS collection_window_pending_usage
    ON public.uns_collection_storage_window(id) INCLUDE (queued_events,queued_bytes) WHERE status='pending';
CREATE OR REPLACE FUNCTION public.collection_window_source_generations(intent jsonb) RETURNS xid8[]
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
WITH top AS (
  SELECT intent->>'generation' AS value,ltrim(intent->>'generation','0') AS normalized
 )
 SELECT CASE WHEN COALESCE(top.value,'')<>''
 THEN CASE WHEN top.value ~ '^[0-9]+$' AND top.normalized<>''
  AND (length(top.normalized)<20 OR (length(top.normalized)=20 AND top.normalized COLLATE "C"<='18446744073709551615'))
  THEN ARRAY[top.normalized::xid8] ELSE '{}'::xid8[] END
 ELSE (SELECT COALESCE(array_agg(DISTINCT generation) FILTER(WHERE generation IS NOT NULL),'{}'::xid8[])
  FROM (SELECT CASE WHEN value ~ '^[0-9]+$' AND normalized<>''
    AND (length(normalized)<20 OR (length(normalized)=20 AND normalized COLLATE "C"<='18446744073709551615'))
    THEN normalized::xid8 END AS generation
   FROM (SELECT value->>'generation' AS value,ltrim(value->>'generation','0') AS normalized FROM jsonb_array_elements(
    CASE WHEN jsonb_typeof(intent->'samples')='array' THEN intent->'samples' ELSE '[]'::jsonb END)) members) safe) END
 FROM top
$$;
REVOKE ALL ON FUNCTION public.collection_window_source_generations(jsonb) FROM PUBLIC;
ALTER TABLE public.uns_collection_storage_window ADD COLUMN IF NOT EXISTS source_generations xid8[]
 GENERATED ALWAYS AS (public.collection_window_source_generations(payload)) STORED;
CREATE INDEX IF NOT EXISTS collection_window_source_generation_lookup
 ON public.uns_collection_storage_window USING gin(source_generations);
CREATE INDEX IF NOT EXISTS idx_collection_storage_window_pending
    ON public.uns_collection_storage_window(id) WHERE status='pending';
CREATE INDEX IF NOT EXISTS idx_collection_storage_window_completed
    ON public.uns_collection_storage_window(updated_time) WHERE status='done';
CREATE TABLE IF NOT EXISTS public.uns_collection_storage_window_page (
    window_id bigint NOT NULL REFERENCES public.uns_collection_storage_window(id) ON DELETE CASCADE,
    offset_index integer NOT NULL,
    batch_id uuid NOT NULL UNIQUE,
    sample_count integer NOT NULL CHECK (sample_count > 0 AND sample_count <= 16384),
    payload jsonb NOT NULL,
    status varchar(16) NOT NULL DEFAULT 'pending',
    result jsonb,
    confirmed_at timestamptz,
    retention_recovered_at timestamptz,
    PRIMARY KEY(window_id,offset_index)
);
REVOKE ALL ON public.uns_collection_storage_window_page FROM PUBLIC;
ALTER TABLE public.uns_collection_storage_window_page ENABLE ROW LEVEL SECURITY;
CREATE INDEX IF NOT EXISTS collection_window_page_retention_pending
    ON public.uns_collection_storage_window_page(window_id,offset_index)
    WHERE retention_recovered_at IS NULL AND status IN ('done','rejected');

CREATE TABLE IF NOT EXISTS public.uns_collection_storage_record_backfill (
    id bigint GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
    center_id text NOT NULL,
    collection_id text NOT NULL,
    destination_revision bigint NOT NULL,
    target_collection_id text NOT NULL,
    record_id text NOT NULL,
    event_id text NOT NULL UNIQUE,
    receive_policy jsonb NOT NULL,
    value jsonb NOT NULL,
    release_at_ms bigint NOT NULL DEFAULT 0,
    upload_policy_revision bigint,
    created_at timestamptz NOT NULL DEFAULT now(),
    next_attempt_at timestamptz NOT NULL DEFAULT 'epoch',
    failure text NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS collection_record_backfill_destination
    ON public.uns_collection_storage_record_backfill(center_id,collection_id,destination_revision,id)
    WHERE failure='';
CREATE INDEX IF NOT EXISTS collection_record_backfill_record
    ON public.uns_collection_storage_record_backfill(center_id,collection_id,record_id)
    WHERE failure='';

CREATE TABLE IF NOT EXISTS public.uns_collection_storage_record_backfill_latest (
    center_id text NOT NULL,
    collection_id text NOT NULL,
    destination_revision bigint NOT NULL,
    record_id text NOT NULL,
    record_hash text NOT NULL,
    PRIMARY KEY(center_id,collection_id,destination_revision,record_id)
);
REVOKE ALL ON public.uns_collection_storage_record_backfill,public.uns_collection_storage_record_backfill_latest FROM PUBLIC;
ALTER TABLE public.uns_collection_storage_record_backfill ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.uns_collection_storage_record_backfill_latest ENABLE ROW LEVEL SECURITY;
