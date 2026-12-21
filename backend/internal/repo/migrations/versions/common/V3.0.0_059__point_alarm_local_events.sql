-- Retain pre-upgrade receipt IDs for deduplication. Only new events have snapshots.
ALTER TABLE point_alarm_local_receipt
    ADD COLUMN IF NOT EXISTS stream_id BIGINT,
    ADD COLUMN IF NOT EXISTS event_data JSONB,
    ADD COLUMN IF NOT EXISTS opened_at BIGINT,
    ADD COLUMN IF NOT EXISTS resolved_at BIGINT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS resolved_reason TEXT,
    ADD COLUMN IF NOT EXISTS acknowledged_at BIGINT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS acknowledged_by BIGINT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS notify_state TEXT;
CREATE INDEX IF NOT EXISTS point_alarm_local_stream_time ON point_alarm_local_receipt
    (stream_id, (COALESCE(NULLIF(resolved_at, 0), opened_at)) DESC, event_id);
