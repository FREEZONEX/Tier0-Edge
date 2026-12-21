CREATE TABLE public.uns_stream_rollout_binding (
    identity TEXT PRIMARY KEY REFERENCES public.uns_stream_release_intent (identity),
    center_id TEXT NOT NULL,
    actor TEXT NOT NULL,
    target_id TEXT NOT NULL,
    generation TEXT NOT NULL,
    stream_id BIGINT NOT NULL,
    version_id BIGINT NOT NULL,
    staged_revision BIGINT NOT NULL,
    source_id BIGINT NOT NULL,
    entry_id TEXT NOT NULL,
    resource_ref TEXT NOT NULL,
    collection_id TEXT NOT NULL,
    target_collection_id TEXT NOT NULL,
    record_id TEXT NOT NULL,
    sample_field TEXT NOT NULL,
    active BOOLEAN NOT NULL DEFAULT FALSE,
    activated_at BIGINT NOT NULL DEFAULT 0,
    UNIQUE (center_id, target_id, generation)
);

CREATE UNIQUE INDEX idx_stream_rollout_active_binding
    ON public.uns_stream_rollout_binding (stream_id) WHERE active;

CREATE TABLE public.uns_stream_rollout_sample (
    binding_identity TEXT PRIMARY KEY REFERENCES public.uns_stream_rollout_binding (identity),
    run_id TEXT NOT NULL,
    ordinal INTEGER NOT NULL CHECK (ordinal >= 0),
    event_id TEXT NOT NULL,
    sample_time BIGINT NOT NULL,
    input_received_at BIGINT NOT NULL
);

ALTER TABLE public.uns_stream_run ADD COLUMN rollout_binding_identity TEXT NOT NULL DEFAULT '';
