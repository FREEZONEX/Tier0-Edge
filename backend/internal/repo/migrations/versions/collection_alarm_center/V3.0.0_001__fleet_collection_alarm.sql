-- Fleet Center platform data, applied only by MigrateCollectionAlarmCenter.
CREATE TABLE IF NOT EXISTS fleet_collection_alarm_record (
    node_id TEXT NOT NULL,
    instance_id TEXT NOT NULL,
    rule_id TEXT NOT NULL,
    kind TEXT NOT NULL,
    severity TEXT NOT NULL,
    state TEXT NOT NULL CHECK (state IN ('open', 'resolved')),
    sequence BIGINT NOT NULL CHECK (sequence > 0),
    occurred_at BIGINT NOT NULL,
    event_id TEXT NOT NULL,
    event_data JSONB NOT NULL,
    acknowledged_at BIGINT NOT NULL DEFAULT 0,
    acknowledged_by BIGINT NOT NULL DEFAULT 0,
    PRIMARY KEY (node_id, instance_id)
);
CREATE INDEX IF NOT EXISTS idx_fleet_collection_alarm_record_history
    ON fleet_collection_alarm_record (node_id, occurred_at DESC, instance_id);

CREATE TABLE IF NOT EXISTS fleet_collection_alarm_event (
    node_id TEXT NOT NULL,
    event_id TEXT NOT NULL,
    instance_id TEXT NOT NULL,
    sequence BIGINT NOT NULL CHECK (sequence > 0),
    digest TEXT NOT NULL,
    event_data JSONB NOT NULL,
    received_at BIGINT NOT NULL,
    notify_state TEXT NOT NULL CHECK (notify_state IN ('pending', 'sent', 'skipped')),
    notify_message_id BIGINT NOT NULL DEFAULT 0,
    notify_attempts INTEGER NOT NULL DEFAULT 0,
    notify_after BIGINT NOT NULL DEFAULT 0,
    PRIMARY KEY (node_id, event_id),
    UNIQUE (node_id, instance_id, sequence)
);
CREATE INDEX IF NOT EXISTS idx_fleet_collection_alarm_event_pending
    ON fleet_collection_alarm_event (notify_after, received_at, node_id, event_id)
    WHERE notify_state = 'pending';
CREATE INDEX IF NOT EXISTS idx_fleet_collection_alarm_event_pending_instance
    ON fleet_collection_alarm_event (node_id, instance_id, sequence)
    WHERE notify_state = 'pending';

CREATE TABLE IF NOT EXISTS fleet_collection_alarm_notification (
    node_id TEXT PRIMARY KEY,
    revision BIGINT NOT NULL CHECK (revision > 0),
    config JSONB NOT NULL
);
