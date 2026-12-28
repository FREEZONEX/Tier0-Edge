SET LOCAL lock_timeout = '10s';

-- Existing obligations keep their original eligibility. A later change to the
-- upload interval cannot move a batch admitted under a previous policy.
ALTER TABLE public.uns_collection_storage_sample_backfill
    ADD COLUMN IF NOT EXISTS release_at_ms bigint NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS upload_policy_revision bigint;
ALTER TABLE public.uns_collection_storage_sample_backfill_batch
    ADD COLUMN IF NOT EXISTS release_at_ms bigint NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS upload_policy_revision bigint;

ALTER TABLE public.uns_collection_storage_record_backfill
    ADD COLUMN IF NOT EXISTS release_at_ms bigint NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS upload_policy_revision bigint;

-- PostgreSQL coalesces an identical channel and payload until the outer
-- transaction commits. Rollbacks produce no wakeup. No business data crosses
-- this channel. The durable tables are the sole source of work and leases.
CREATE OR REPLACE FUNCTION public.notify_fleet_storage() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog AS $$
BEGIN
    PERFORM pg_notify('tier0_fleet_storage', TG_ARGV[0]);
    RETURN NULL;
END $$;

CREATE OR REPLACE TRIGGER wake_fleet_storage AFTER INSERT
    ON public.uns_collection_storage_window FOR EACH STATEMENT
    EXECUTE FUNCTION public.notify_fleet_storage('window');
CREATE OR REPLACE TRIGGER wake_fleet_storage AFTER INSERT
    ON public.uns_collection_storage_outbox FOR EACH STATEMENT
    EXECUTE FUNCTION public.notify_fleet_storage('outbox');
CREATE OR REPLACE TRIGGER wake_fleet_storage AFTER INSERT
    ON public.uns_collection_storage_sample_backfill FOR EACH STATEMENT
    EXECUTE FUNCTION public.notify_fleet_storage('backfill');
CREATE OR REPLACE TRIGGER wake_fleet_storage AFTER INSERT
    ON public.uns_collection_storage_sample_backfill_batch FOR EACH STATEMENT
    EXECUTE FUNCTION public.notify_fleet_storage('backfill');
CREATE OR REPLACE TRIGGER wake_fleet_storage AFTER INSERT
    ON public.uns_collection_storage_record_backfill FOR EACH STATEMENT
    EXECUTE FUNCTION public.notify_fleet_storage('record');
CREATE OR REPLACE TRIGGER wake_fleet_storage AFTER INSERT
    ON public.uns_collection_legacy_sample_batch_ack FOR EACH STATEMENT
    EXECUTE FUNCTION public.notify_fleet_storage('retention');
-- An upsert can first issue an UPDATE matching zero rows. Only the actual
-- mapping change makes deferred definitions eligible for backfill.
CREATE OR REPLACE TRIGGER wake_fleet_storage AFTER INSERT OR UPDATE OF center_id,target_collection_id,target_revision,source_revision,last_error
    ON public.uns_storage_collection_mapping FOR EACH ROW
    WHEN (NEW.target_collection_id <> '' AND NEW.target_revision > 0 AND NEW.last_error = '')
    EXECUTE FUNCTION public.notify_fleet_storage('mapping');

-- The repair CLI reopens a parked event with UPDATE. Ordinary leases and
-- retries keep status pending and must not wake their own consumer.
CREATE OR REPLACE TRIGGER wake_fleet_storage_replay AFTER UPDATE OF status
    ON public.uns_collection_storage_outbox FOR EACH ROW
    WHEN (OLD.status IN ('rejected','blocked') AND NEW.status='pending')
    EXECUTE FUNCTION public.notify_fleet_storage('outbox');

CREATE OR REPLACE TRIGGER wake_fleet_definition AFTER INSERT OR UPDATE OF revision,deleted_at
    ON public.uns_meta FOR EACH ROW
    WHEN (NEW.kind='collection' AND NEW.mount_id IS NULL AND COALESCE(NEW.origin_node_id,'')='')
    EXECUTE FUNCTION public.notify_fleet_storage('definition');
-- Setting an upload interval alone may create the policy row. That does
-- not change the selected collections or require a definition sweep.
CREATE OR REPLACE TRIGGER wake_fleet_selection AFTER INSERT
    ON public.uns_storage_policy FOR EACH ROW
    WHEN (NEW.id='edge' AND (NEW.scope_revision IS NOT NULL OR NEW.destination_revision IS NOT NULL))
    EXECUTE FUNCTION public.notify_fleet_storage('selection');
CREATE OR REPLACE TRIGGER wake_fleet_selection_changed AFTER UPDATE OF scope_revision,destination_revision,center_id
    ON public.uns_storage_policy FOR EACH ROW
    WHEN (NEW.id='edge' AND (OLD.scope_revision IS DISTINCT FROM NEW.scope_revision
        OR OLD.destination_revision IS DISTINCT FROM NEW.destination_revision
        OR OLD.center_id IS DISTINCT FROM NEW.center_id))
    EXECUTE FUNCTION public.notify_fleet_storage('selection');
CREATE OR REPLACE TRIGGER wake_fleet_mapping_removed AFTER DELETE
    ON public.uns_storage_collection_mapping FOR EACH ROW
    EXECUTE FUNCTION public.notify_fleet_storage('definition');
