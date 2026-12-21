-- Pure Source computations use an input-digest receipt in the same transaction
-- as Record/Sample/checkpoint writes. Existing output-digest receipts remain
-- unchanged and continue to recover already admitted executions.
ALTER TABLE public.uns_stream_commit_receipt
    DROP CONSTRAINT uns_stream_commit_receipt_data_check;
ALTER TABLE public.uns_stream_commit_receipt
    ADD CONSTRAINT uns_stream_commit_receipt_data_check CHECK (
        data ?& ARRAY['type','payload'] AND data->>'type' IS NOT NULL AND jsonb_typeof(data)='object'
        AND data->>'type' IN ('ingestReceipt','programMetadataCommit','programCheckpointCommit','programSourceCommit')
        AND jsonb_typeof(data->'payload')='object'
        AND (data->'payload') ? 'digest' AND data->'payload'->>'digest' IS NOT NULL
        AND data->'payload'->>'digest' ~ '^[0-9a-f]{64}$'
    );

CREATE OR REPLACE FUNCTION public.reject_legacy_stream_meta_task() RETURNS trigger
LANGUAGE plpgsql SET search_path=pg_catalog AS $legacy_fence$
BEGIN
 IF NEW.kind='task' AND NEW.data->>'type' IN
     ('programCheckpoint','ingestReceipt','programMetadataCommit','programCheckpointCommit','programSourceCommit','metadataEventOutbox') THEN
  RAISE EXCEPTION 'private Stream runtime storage requires the updated Backend' USING ERRCODE='55000';
 END IF;
 RETURN NEW;
END $legacy_fence$;
REVOKE ALL ON FUNCTION public.reject_legacy_stream_meta_task() FROM PUBLIC;
