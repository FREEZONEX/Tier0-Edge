-- An immutable ingress batch has one receipt per frozen execution target.
-- Member hashes are packed SHA-256 values in ascending order for bounded trace
-- expansion. A negative outcome encodes local acceptance as -1 - write count.
CREATE TABLE public.uns_stream_batch_receipt (
    batch_id varchar(128) NOT NULL, stream_id bigint NOT NULL, version_id bigint NOT NULL, entry_id varchar(128) NOT NULL,
    fingerprint bytea NOT NULL CHECK (octet_length(fingerprint)=32),
    run_ids bytea NOT NULL, outcomes smallint[] NOT NULL,
    input_count integer GENERATED ALWAYS AS (cardinality(outcomes)) STORED,
    local_inputs integer NOT NULL, zero_outputs integer NOT NULL, committed_writes integer NOT NULL,
    created_at bigint NOT NULL, replay_expires_at bigint NOT NULL,
    pending_events bytea,
    PRIMARY KEY (batch_id,stream_id,version_id,entry_id),
    CHECK (input_count BETWEEN 0 AND 1024 AND octet_length(run_ids)=32*input_count),
    CHECK (local_inputs BETWEEN 0 AND input_count AND zero_outputs BETWEEN 0 AND input_count-local_inputs AND committed_writes>=0)
);
CREATE INDEX idx_stream_batch_observation ON public.uns_stream_batch_receipt(stream_id,version_id,created_at);
CREATE INDEX idx_stream_batch_expiry ON public.uns_stream_batch_receipt(created_at) WHERE local_inputs=0;
ALTER TABLE public.uns_stream_batch_receipt ENABLE ROW LEVEL SECURITY;
REVOKE ALL ON public.uns_stream_batch_receipt FROM PUBLIC;

CREATE FUNCTION public.capture_stream_batch_diagnostic() RETURNS trigger LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
    PERFORM public.add_stream_diagnostic_minute(NEW.stream_id,NEW.version_id,NEW.entry_id,'succeeded','',
        NEW.input_count,NEW.input_count,NEW.zero_outputs,NEW.committed_writes,
        NEW.created_at,NEW.created_at,NULL,NEW.created_at,CASE WHEN NEW.committed_writes>0 THEN NEW.created_at END);
    RETURN NULL;
END $$;
-- Batches that share a minute shard can write independent Samples concurrently.
-- Take the counter-row lock only after the business work, just before commit.
CREATE CONSTRAINT TRIGGER stream_diagnostic_batch AFTER INSERT ON public.uns_stream_batch_receipt
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW WHEN (NEW.input_count>0) EXECUTE FUNCTION public.capture_stream_batch_diagnostic();
REVOKE ALL ON FUNCTION public.capture_stream_batch_diagnostic() FROM PUBLIC;
