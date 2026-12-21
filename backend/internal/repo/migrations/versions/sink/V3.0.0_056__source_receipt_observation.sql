-- Pure Source success has no Run row. Bound diagnostic scans to the active
-- release and time window using the atomically committed private receipt.
CREATE INDEX idx_stream_source_receipt_observation ON public.uns_stream_commit_receipt
    ((data->'payload'->>'streamId'), (data->'payload'->>'versionId'), created_at DESC, id DESC)
    WHERE data->>'type'='programSourceCommit';
