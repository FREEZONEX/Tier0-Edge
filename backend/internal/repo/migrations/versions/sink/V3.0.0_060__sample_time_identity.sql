-- Keep the migration and its ledger entry in one transaction. Serialize
-- against metadata and Sample writers before inspecting legacy keys.
SELECT pg_advisory_xact_lock(814206108);
LOCK TABLE public.uns_sample IN ACCESS EXCLUSIVE MODE;

DO $migration$
DECLARE
    conflict record;
    chunk regclass;
    compressed_chunks regclass[] := ARRAY[]::regclass[];
    compression_jobs integer[];
    job integer;
    compression_enabled boolean := false;
BEGIN
    SELECT collection_id, record_id, time INTO conflict
    FROM public.uns_sample
    GROUP BY collection_id, record_id, time
    HAVING count(DISTINCT (data, quality, binding_id, source_id, stream_id, epoch, seq, producer_id)) > 1
    LIMIT 1;
    IF FOUND THEN
        RAISE EXCEPTION 'Conflicting Sample values for collection %, record %, time %',
            conflict.collection_id, conflict.record_id, conflict.time
            USING ERRCODE = '23505', HINT = 'Resolve the old Sample rows at this key before retrying the migration.';
    END IF;

    IF EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'timescaledb') THEN
        SELECT COALESCE(bool_or(h.compression_enabled), false) INTO compression_enabled
        FROM timescaledb_information.hypertables h
        WHERE h.hypertable_schema = 'public' AND h.hypertable_name = 'uns_sample';
    END IF;
    IF compression_enabled THEN
        SELECT array_agg(job_id) INTO compression_jobs
        FROM timescaledb_information.jobs
        WHERE hypertable_schema = 'public' AND hypertable_name = 'uns_sample'
          AND proc_name = 'policy_compression' AND scheduled;
        FOREACH job IN ARRAY COALESCE(compression_jobs, ARRAY[]::integer[]) LOOP
            PERFORM alter_job(job, scheduled => false);
        END LOOP;
        FOR chunk IN
            SELECT format('%I.%I', chunk_schema, chunk_name)::regclass
            FROM timescaledb_information.chunks
            WHERE hypertable_schema = 'public' AND hypertable_name = 'uns_sample' AND is_compressed
        LOOP
            PERFORM decompress_chunk(chunk);
            compressed_chunks := array_append(compressed_chunks, chunk);
        END LOOP;
        ALTER TABLE public.uns_sample SET (timescaledb.compress_orderby = 'time DESC');
    END IF;

    -- Identical values retain the earliest reception and a deterministic tie-breaker.
    WITH duplicates AS (
        SELECT collection_id, record_id, time, id,
               row_number() OVER (PARTITION BY collection_id, record_id, time ORDER BY received_at, id) AS occurrence
        FROM public.uns_sample
    )
    DELETE FROM public.uns_sample s USING duplicates d
    WHERE d.occurrence > 1
      AND (s.collection_id, s.record_id, s.time, s.id) = (d.collection_id, d.record_id, d.time, d.id);

    DROP TRIGGER IF EXISTS uns_sample_logical_identity ON public.uns_sample;
    DROP FUNCTION IF EXISTS public.check_sample_logical_identity();
    DROP INDEX IF EXISTS public.idx_uns_sample_history;
    DROP INDEX IF EXISTS public.idx_uns_sample_sync_history;
    ALTER TABLE public.uns_sample DROP CONSTRAINT uns_sample_pkey;
    ALTER TABLE public.uns_sample DROP COLUMN id;
    ALTER TABLE public.uns_sample ADD CONSTRAINT uns_sample_pkey PRIMARY KEY (collection_id, record_id, time);
    CREATE INDEX idx_uns_sample_sync_history ON public.uns_sample (collection_id, time, record_id);

    FOREACH chunk IN ARRAY compressed_chunks LOOP
        PERFORM compress_chunk(chunk);
    END LOOP;
    FOREACH job IN ARRAY COALESCE(compression_jobs, ARRAY[]::integer[]) LOOP
        PERFORM alter_job(job, scheduled => true);
    END LOOP;
END
$migration$;

CREATE OR REPLACE FUNCTION public.configure_sample_timeseries(
    retention_years integer DEFAULT 10, compression_after_days integer DEFAULT 90
) RETURNS text LANGUAGE plpgsql AS $function$
DECLARE
    hypertable_exists boolean;
    previous_lock_timeout text;
BEGIN
    IF retention_years<=0 OR compression_after_days<0 THEN
        RAISE EXCEPTION 'invalid Sample storage policy' USING ERRCODE='22023';
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_extension WHERE extname='timescaledb') THEN
        RETURN 'plain';
    END IF;
    BEGIN
        SELECT EXISTS (
            SELECT 1 FROM timescaledb_information.hypertables
            WHERE hypertable_schema='public' AND hypertable_name='uns_sample'
        ) INTO hypertable_exists;
    EXCEPTION WHEN OTHERS THEN
        RAISE WARNING 'Sample TimescaleDB catalog unavailable; keep existing storage: %', SQLERRM;
        RETURN 'unavailable';
    END;
    IF NOT hypertable_exists THEN
        previous_lock_timeout := current_setting('lock_timeout');
        BEGIN
            PERFORM set_config('lock_timeout','5s',true);
            IF NOT pg_try_advisory_xact_lock(814206108) THEN
                RAISE EXCEPTION 'UNS metadata is busy' USING ERRCODE='55P03';
            END IF;
            -- Lock referenced ordinary tables first, as required for conversion
            -- with retained data and foreign keys. Never drop those references.
            LOCK TABLE public.uns_meta,public.uns_record IN SHARE ROW EXCLUSIVE MODE;
            PERFORM create_hypertable('public.uns_sample'::regclass,'time',
                chunk_time_interval=>INTERVAL '7 days',migrate_data=>true,if_not_exists=>true);
        EXCEPTION WHEN OTHERS THEN
            RAISE WARNING 'Sample hypertable conversion unavailable; use plain PostgreSQL table: %', SQLERRM;
            PERFORM set_config('lock_timeout',previous_lock_timeout,true);
            RETURN 'plain';
        END;
        PERFORM set_config('lock_timeout',previous_lock_timeout,true);
    END IF;
    -- Optional optimizations must not prevent Sample reads/writes or startup.
    BEGIN
        IF NOT EXISTS (
            SELECT 1 FROM timescaledb_information.jobs
            WHERE hypertable_schema='public' AND hypertable_name='uns_sample'
              AND proc_name='policy_retention'
              AND (config->>'drop_after')::interval=make_interval(years=>retention_years)
        ) THEN
            PERFORM remove_retention_policy('public.uns_sample'::regclass,if_exists=>true);
            PERFORM add_retention_policy('public.uns_sample'::regclass,make_interval(years=>retention_years));
        END IF;
    EXCEPTION WHEN OTHERS THEN
        RAISE WARNING 'Sample retention policy unavailable: %', SQLERRM;
    END;
    BEGIN
        IF compression_after_days=0 THEN
            PERFORM remove_compression_policy('public.uns_sample'::regclass,if_exists=>true);
        ELSIF NOT EXISTS (
            SELECT 1 FROM timescaledb_information.jobs
            WHERE hypertable_schema='public' AND hypertable_name='uns_sample'
              AND proc_name='policy_compression'
              AND (config->>'compress_after')::interval=make_interval(days=>compression_after_days)
              AND schedule_interval=INTERVAL '7 days'
        ) THEN
            ALTER TABLE public.uns_sample SET (
                timescaledb.compress,
                timescaledb.compress_segmentby='collection_id,record_id',
                timescaledb.compress_orderby='time DESC'
            );
            PERFORM remove_compression_policy('public.uns_sample'::regclass,if_exists=>true);
            PERFORM add_compression_policy('public.uns_sample'::regclass,
                compress_after=>make_interval(days=>compression_after_days),
                schedule_interval=>INTERVAL '7 days',initial_start=>now()+INTERVAL '7 days');
        END IF;
    EXCEPTION WHEN OTHERS THEN
        RAISE WARNING 'Sample compression policy unavailable: %', SQLERRM;
    END;
    RETURN 'hypertable';
END
$function$;
REVOKE ALL ON FUNCTION public.configure_sample_timeseries(integer,integer) FROM PUBLIC;
