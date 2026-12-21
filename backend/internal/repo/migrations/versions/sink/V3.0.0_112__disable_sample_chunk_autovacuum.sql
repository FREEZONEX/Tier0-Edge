-- Sample chunks are append-only: vacuum/analyze work on a multi-GB chunk
-- competes with live ingestion and WAL checkpoint I/O during sustained
-- high-rate acquisition. Apply autovacuum_enabled=false on the hypertable;
-- TimescaleDB propagates the storage parameter to existing and future chunks.
SET LOCAL lock_timeout = '10s';
ALTER TABLE public.uns_sample SET (autovacuum_enabled = false);
