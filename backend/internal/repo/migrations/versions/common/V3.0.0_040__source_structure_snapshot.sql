CREATE TABLE IF NOT EXISTS source_structure_snapshot (
    stream_id BIGINT NOT NULL,
    source_id BIGINT NOT NULL,
    version_id BIGINT NOT NULL,
    scanned_at BIGINT NOT NULL,
    tags JSONB NOT NULL,
    PRIMARY KEY (stream_id, source_id)
);
