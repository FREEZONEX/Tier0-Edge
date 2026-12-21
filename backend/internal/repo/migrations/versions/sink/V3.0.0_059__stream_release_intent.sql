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
