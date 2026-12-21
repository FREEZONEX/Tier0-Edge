-- Preserve indexed run evidence after confirmed cloud business payloads are cleared.
CREATE INDEX IF NOT EXISTS idx_stream_cloud_output_run ON public.uns_collection_storage_outbox((payload->>'runId'),id) WHERE event_type='stream.cloud-output.deliver';
