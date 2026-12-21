CREATE TABLE IF NOT EXISTS point_alarm_audience (
    id TEXT PRIMARY KEY,
    scope TEXT NOT NULL,
    recipients JSONB NOT NULL
);
CREATE TABLE IF NOT EXISTS point_alarm_local_receipt (
    event_id TEXT PRIMARY KEY
);
