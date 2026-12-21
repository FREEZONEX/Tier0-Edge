-- An absent or empty policy preserves existing access. Retain revision on clear
-- so an earlier editor cannot overwrite a newer membership decision.
CREATE TABLE iam_stream_access (
    node_id TEXT NOT NULL,
    stream_id BIGINT NOT NULL CHECK (stream_id > 0),
    revision BIGINT NOT NULL CHECK (revision > 0),
    principals JSONB NOT NULL CHECK (jsonb_typeof(principals) = 'array'),
    PRIMARY KEY (node_id, stream_id)
);
