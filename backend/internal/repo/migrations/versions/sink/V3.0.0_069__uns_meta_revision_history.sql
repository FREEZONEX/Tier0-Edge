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
