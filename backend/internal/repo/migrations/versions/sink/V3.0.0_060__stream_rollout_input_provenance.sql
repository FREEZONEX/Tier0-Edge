-- Capture the original Source event time and point before execution. These
-- fields distinguish a new rollout sample from a delayed old RAW envelope.
ALTER TABLE public.uns_stream_run
    ADD COLUMN IF NOT EXISTS input_received_at BIGINT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS input_resource_ref TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_stream_rollout_input
    ON public.uns_stream_run (stream_id, version_id, source_id, entry_id, input_received_at, created_at)
    WHERE model = 'program' AND status = 'succeeded';
