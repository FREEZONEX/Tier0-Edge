-- Start at cutover. Existing Runs and receipts remain authoritative for replay
-- and the existing observation API. Old history is aged out in bounded batches.
SET LOCAL lock_timeout = '10s';
CREATE TABLE public.uns_stream_diagnostic_minute (
    bucket_start bigint NOT NULL, stream_id bigint NOT NULL, version_id bigint NOT NULL,
    entry_id varchar(128) NOT NULL, status varchar(32) NOT NULL, error_code varchar(64) NOT NULL,
    shard smallint NOT NULL,
    inputs bigint NOT NULL, occurrences bigint NOT NULL, zero_outputs bigint NOT NULL, committed_writes bigint NOT NULL,
    first_at bigint NOT NULL, last_at bigint NOT NULL, first_run_id varchar(64),
    last_input_at bigint, last_write_at bigint,
    PRIMARY KEY (bucket_start, stream_id, version_id, entry_id, status, error_code, shard)
) WITH (fillfactor=75);
CREATE INDEX idx_stream_diagnostic_release_minute ON public.uns_stream_diagnostic_minute(stream_id, version_id, bucket_start DESC);
REVOKE ALL ON TABLE public.uns_stream_diagnostic_minute FROM PUBLIC;
ALTER TABLE public.uns_stream_diagnostic_minute ENABLE ROW LEVEL SECURITY;
CREATE TABLE public.uns_stream_diagnostic_retention (
    id smallint PRIMARY KEY CHECK (id=1), available_from bigint NOT NULL,
    run_scan_finished_at bigint NOT NULL DEFAULT 0, run_scan_id varchar(64) NOT NULL DEFAULT '',
    slot_scan_due_at bigint NOT NULL DEFAULT 0, slot_scan_id varchar(64) NOT NULL DEFAULT ''
);
INSERT INTO public.uns_stream_diagnostic_retention(id,available_from) VALUES (1,floor(extract(epoch FROM clock_timestamp())/60)::bigint*60000);
REVOKE ALL ON TABLE public.uns_stream_diagnostic_retention FROM PUBLIC;
ALTER TABLE public.uns_stream_diagnostic_retention ENABLE ROW LEVEL SECURITY;

-- Normal traffic uses a bounded set of writer lanes so independent transactions
-- need not take the same counter lock. An incident always has one row per key.
CREATE FUNCTION public.add_stream_diagnostic_minute(
    stream_key bigint, version_key bigint, entry_key text, outcome text, code text,
    input_count bigint, occurrence_count bigint, empty_count bigint, write_count bigint,
    first_ms bigint, last_ms bigint, example_id text, input_ms bigint, write_ms bigint
) RETURNS void LANGUAGE sql SET search_path=pg_catalog AS $$
    INSERT INTO public.uns_stream_diagnostic_minute AS m
        (bucket_start,stream_id,version_id,entry_id,status,error_code,shard,
         inputs,occurrences,zero_outputs,committed_writes,first_at,last_at,first_run_id,last_input_at,last_write_at)
    SELECT first_ms / 60000 * 60000,stream_key,version_key,entry_key,outcome,code,
        CASE WHEN outcome IN ('admitted','succeeded') THEN pg_backend_pid()%16 ELSE 0 END,
        input_count,occurrence_count,empty_count,write_count,first_ms,last_ms,example_id,input_ms,write_ms
    FROM public.uns_stream_diagnostic_retention WHERE id=1 AND first_ms>=available_from
    ON CONFLICT (bucket_start,stream_id,version_id,entry_id,status,error_code,shard) DO UPDATE SET
        inputs=m.inputs+excluded.inputs, occurrences=m.occurrences+excluded.occurrences,
        zero_outputs=m.zero_outputs+excluded.zero_outputs, committed_writes=m.committed_writes+excluded.committed_writes,
        first_at=least(m.first_at,excluded.first_at), last_at=greatest(m.last_at,excluded.last_at),
        first_run_id=CASE WHEN (excluded.first_at,excluded.first_run_id)<(m.first_at,m.first_run_id)
                          THEN excluded.first_run_id ELSE m.first_run_id END,
        last_input_at=greatest(m.last_input_at,excluded.last_input_at), last_write_at=greatest(m.last_write_at,excluded.last_write_at);
$$;
REVOKE ALL ON FUNCTION public.add_stream_diagnostic_minute(bigint,bigint,text,text,text,bigint,bigint,bigint,bigint,bigint,bigint,text,bigint,bigint) FROM PUBLIC;

-- Only public diagnostic categories may become metric dimensions. Legacy free
-- text, SQL, addresses, and hostError observations must never enter the key.
CREATE FUNCTION public.stream_diagnostic_error_code(outcome text, summary jsonb) RETURNS text
LANGUAGE sql IMMUTABLE SET search_path=pg_catalog AS $$
    SELECT CASE
        WHEN outcome='unknown' THEN 'RESULT_UNKNOWN'
        WHEN outcome NOT IN ('failed','partial-failure') THEN ''
        WHEN summary->>'errorCode' IN (
            'HOST_CALL_FAILED','EXECUTION_FAILED','RESULT_UNKNOWN','SCRIPT_TIMEOUT','SCRIPT_INVALID','OUTPUT_INVALID_output',
            'COMPUTED_CONSTRAINT_FAILED','SINK_COMMIT_FAILED','SOURCE_SQL_FAILED','SOURCE_SQL_INVALID','SOURCE_SQL_OBJECT_NOT_FOUND',
            'SOURCE_SQL_PERMISSION_DENIED','SOURCE_SQL_AUTH_FAILED','SOURCE_READ_TIMEOUT','SOURCE_DNS_FAILED','SOURCE_TLS_FAILED',
            'SOURCE_CONNECTION_REFUSED','SOURCE_DEVICE_CONNECT_FAILED','SOURCE_DEVICE_SESSION_FAILED','SOURCE_CREDENTIAL_UNAVAILABLE',
            'SOURCE_NODE_READ_FAILED','SOURCE_PREVIEW_NO_SAMPLE','SOURCE_PREVIEW_WATCH_FAILED','SOURCE_RESPONSE_INVALID',
            'SOURCE_CURSOR_INVALID','SOURCE_FILE_CHANGED','SOURCE_SNAPSHOT_CORRUPT','SOURCE_TABLE_MISSING','SOURCE_KEY_INVALID',
            'SOURCE_FILE_INCOMPLETE','SOURCE_RESOURCE_LIMIT','SOURCE_FILE_AUTH_REJECTED','SOURCE_FILE_VERSION_UNAVAILABLE',
            'SOURCE_RESPONSE_PARTIAL','SOURCE_JOB_FAILED','SOURCE_JOB_OUTCOME_UNKNOWN','SOURCE_CALL_FORBIDDEN','EDGE_SOURCE_REFERENCE_REJECTED'
        ) OR summary->>'errorCode' ~ '^SOURCE_HTTP_[345][0-9]{2}$' THEN summary->>'errorCode'
        WHEN outcome='partial-failure' AND summary->>'phase'='uns-commit' THEN 'SINK_COMMIT_FAILED'
        ELSE 'EXECUTION_FAILED' END;
$$;
REVOKE ALL ON FUNCTION public.stream_diagnostic_error_code(text,jsonb) FROM PUBLIC;

-- Leave the BEFORE lifecycle trigger (updated_at, finished_at, state_revision)
-- intact. It is independent of the historical status snapshot writer.
DROP TRIGGER stream_runtime_history ON public.uns_stream_run;
DROP FUNCTION public.capture_stream_runtime_history();
CREATE FUNCTION public.capture_stream_run_diagnostic() RETURNS trigger
LANGUAGE plpgsql SET search_path=pg_catalog AS $$
DECLARE
    outcome text := NEW.status;
    accepted boolean := TG_OP='INSERT';
    writes bigint;
BEGIN
    IF outcome='result-unknown' THEN outcome := 'unknown'; END IF;
    IF outcome NOT IN ('succeeded','failed','partial-failure','unknown','dropped','rejected','canceled') THEN
        IF NOT accepted THEN RETURN NULL; END IF;
        outcome := 'admitted';
    END IF;
    IF outcome='succeeded' AND NEW.summary->>'phase'='uns-commit'
        AND coalesce(NEW.summary->>'commitScope','')<>'localAcceptance'
        AND jsonb_typeof(NEW.summary->'targets')='array' THEN
        IF NOT EXISTS (SELECT 1 FROM jsonb_array_elements(NEW.summary->'targets') AS t WHERE t->>'status' IS DISTINCT FROM 'succeeded') THEN
            writes := jsonb_array_length(NEW.summary->'targets');
        END IF;
    END IF;
    PERFORM public.add_stream_diagnostic_minute(NEW.stream_id,NEW.version_id,NEW.entry_id,outcome,
        public.stream_diagnostic_error_code(outcome,NEW.summary),accepted::int,(outcome<>'admitted')::int,
        coalesce((writes=0)::int,0),coalesce(writes,0),NEW.updated_at,NEW.updated_at,
        CASE WHEN outcome NOT IN ('admitted','succeeded') THEN NEW.id END,
        CASE WHEN accepted THEN NEW.updated_at END,CASE WHEN writes>0 THEN NEW.updated_at END);
    RETURN NULL;
END $$;
CREATE TRIGGER stream_diagnostic_insert AFTER INSERT ON public.uns_stream_run
    FOR EACH ROW EXECUTE FUNCTION public.capture_stream_run_diagnostic();
CREATE TRIGGER stream_diagnostic_update AFTER UPDATE OF status ON public.uns_stream_run
    FOR EACH ROW WHEN (OLD.status IS DISTINCT FROM NEW.status) EXECUTE FUNCTION public.capture_stream_run_diagnostic();
REVOKE ALL ON FUNCTION public.capture_stream_run_diagnostic() FROM PUBLIC;

-- A batch of pure-source receipts does one counter update per actual bucket.
-- The transition relation excludes retries skipped by ON CONFLICT DO NOTHING.
CREATE FUNCTION public.capture_stream_receipt_diagnostics() RETURNS trigger
LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
    PERFORM public.add_stream_diagnostic_minute(stream_key,version_key,entry_key,'succeeded','',
        count(*),count(*),count(*) FILTER (WHERE writes=0),coalesce(sum(writes),0),
        min(created_at),max(created_at),NULL,max(created_at),max(created_at) FILTER (WHERE writes>0))
    FROM (
        SELECT created_at,(data->'payload'->>'streamId')::bigint AS stream_key,
            (data->'payload'->>'versionId')::bigint AS version_key,data->'payload'->>'entryId' AS entry_key,
            CASE WHEN coalesce(data->'payload'->>'localAcceptance','false')<>'true'
                THEN (data->'payload'->>'writeCount')::integer END AS writes
        FROM inserted_receipts WHERE data->>'type'='programSourceCommit'
            AND coalesce(data->'payload'->>'visibleRun','false')<>'true'
            AND data->'payload' ?& ARRAY['streamId','versionId','entryId','writeCount']
    ) receipts
    GROUP BY created_at / 60000,stream_key,version_key,entry_key
    ORDER BY created_at / 60000,stream_key,version_key,entry_key;
    RETURN NULL;
END $$;
CREATE TRIGGER stream_diagnostic_receipts AFTER INSERT ON public.uns_stream_commit_receipt
    REFERENCING NEW TABLE AS inserted_receipts FOR EACH STATEMENT EXECUTE FUNCTION public.capture_stream_receipt_diagnostics();
REVOKE ALL ON FUNCTION public.capture_stream_receipt_diagnostics() FROM PUBLIC;

-- Old history is time-ordered and no longer grows. A BRIN avoids building a
-- second full-sized tree on an installation with a large history backlog.
CREATE INDEX idx_stream_old_history_expiry ON public.uns_stream_run_history USING brin(occurred_at);
CREATE INDEX idx_stream_discarded_interval_expiry ON public.uns_stream_interval_outbox(due_at,id) WHERE sent_at=-1 AND id LIKE 'raw1.%';
CREATE INDEX idx_stream_sealed_sent_interval_prune ON public.uns_stream_interval_outbox(due_at,id) WHERE sent_at>0 AND id LIKE 'raw1.%';
CREATE INDEX idx_stream_source_replay_expiry ON public.uns_stream_commit_receipt(created_at,id)
    WHERE data->>'type'='programSourceCommit' AND jsonb_exists(data->'payload','replayExpiresAt')
      AND data->'payload'->'localAcceptance'='false'::jsonb AND NOT (data->'payload' @> '{"visibleRun":true}');
CREATE INDEX idx_stream_diagnostic_run_prune ON public.uns_stream_run(finished_at,id)
    WHERE model='program' AND status IN ('failed','succeeded') AND summary @> '{"usesNATS":true}'
      AND (jsonb_exists(summary,'replayExpiresAt') OR (source_id IS NULL AND input_resource_ref='interval' AND length(message_id)=64));
