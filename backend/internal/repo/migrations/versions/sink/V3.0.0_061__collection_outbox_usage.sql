-- Backfill and install accounting while concurrent outbox writes are blocked.
LOCK TABLE public.uns_collection_storage_outbox IN SHARE ROW EXCLUSIVE MODE;

CREATE TABLE public.uns_collection_storage_outbox_usage (
    singleton boolean PRIMARY KEY CHECK (singleton),
    events bigint NOT NULL CHECK (events >= 0),
    bytes bigint NOT NULL CHECK (bytes >= 0)
);
REVOKE ALL ON public.uns_collection_storage_outbox_usage FROM PUBLIC;
ALTER TABLE public.uns_collection_storage_outbox_usage ENABLE ROW LEVEL SECURITY;

-- Keep the per-row allowance in sync with fleetQueueRowAllowance.
INSERT INTO public.uns_collection_storage_outbox_usage
SELECT true, count(*), COALESCE(sum(octet_length(payload::text)::bigint + 512), 0)
FROM public.uns_collection_storage_outbox
WHERE status = 'pending';

CREATE FUNCTION public.track_collection_storage_outbox_usage() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
    event_delta bigint;
    byte_delta bigint;
BEGIN
    CASE TG_OP
        WHEN 'INSERT' THEN
            SELECT count(*), COALESCE(sum(octet_length(payload::text)::bigint + 512), 0)
            INTO event_delta, byte_delta
            FROM inserted WHERE status = 'pending';
        WHEN 'DELETE' THEN
            SELECT -count(*), -COALESCE(sum(octet_length(payload::text)::bigint + 512), 0)
            INTO event_delta, byte_delta
            FROM removed WHERE status = 'pending';
        WHEN 'UPDATE' THEN
            SELECT count(*) FILTER (WHERE n.status = 'pending') - count(*) FILTER (WHERE o.status = 'pending'),
                   COALESCE(sum(octet_length(n.payload::text)::bigint + 512)
                       FILTER (WHERE n.status = 'pending'), 0)
                   - COALESCE(sum(octet_length(o.payload::text)::bigint + 512)
                       FILTER (WHERE o.status = 'pending'), 0)
            INTO event_delta, byte_delta
            FROM inserted n FULL JOIN removed o USING (id)
            WHERE (n.status = 'pending') IS DISTINCT FROM (o.status = 'pending');
        WHEN 'TRUNCATE' THEN
            UPDATE public.uns_collection_storage_outbox_usage SET events = 0, bytes = 0 WHERE singleton;
            RETURN NULL;
    END CASE;

    -- Claims and retries of pending rows leave the budget unchanged.
    IF event_delta <> 0 OR byte_delta <> 0 THEN
        UPDATE public.uns_collection_storage_outbox_usage
        SET events = events + event_delta, bytes = bytes + byte_delta
        WHERE singleton;
        IF NOT FOUND THEN
            RAISE EXCEPTION 'Collection storage outbox usage row is missing';
        END IF;
    END IF;
    RETURN NULL;
END;
$$;

-- A pending payload rewrite can change its textual size even when JSONB
-- equality holds (for example, 1.0 and 1.00). Leases never update this column.
CREATE FUNCTION public.track_collection_storage_pending_payload() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
    byte_delta bigint := octet_length(NEW.payload::text)::bigint - octet_length(OLD.payload::text)::bigint;
BEGIN
    IF byte_delta <> 0 THEN
        UPDATE public.uns_collection_storage_outbox_usage SET bytes = bytes + byte_delta WHERE singleton;
        IF NOT FOUND THEN
            RAISE EXCEPTION 'Collection storage outbox usage row is missing';
        END IF;
    END IF;
    RETURN NULL;
END;
$$;

CREATE TRIGGER collection_outbox_usage_insert
AFTER INSERT ON public.uns_collection_storage_outbox
REFERENCING NEW TABLE AS inserted
FOR EACH STATEMENT EXECUTE FUNCTION public.track_collection_storage_outbox_usage();

CREATE TRIGGER collection_outbox_usage_update
AFTER UPDATE ON public.uns_collection_storage_outbox
REFERENCING OLD TABLE AS removed NEW TABLE AS inserted
FOR EACH STATEMENT EXECUTE FUNCTION public.track_collection_storage_outbox_usage();

CREATE TRIGGER collection_outbox_usage_payload
AFTER UPDATE OF payload ON public.uns_collection_storage_outbox
FOR EACH ROW WHEN (OLD.status = 'pending' AND NEW.status = 'pending')
EXECUTE FUNCTION public.track_collection_storage_pending_payload();

CREATE TRIGGER collection_outbox_usage_delete
AFTER DELETE ON public.uns_collection_storage_outbox
REFERENCING OLD TABLE AS removed
FOR EACH STATEMENT EXECUTE FUNCTION public.track_collection_storage_outbox_usage();

CREATE TRIGGER collection_outbox_usage_truncate
AFTER TRUNCATE ON public.uns_collection_storage_outbox
FOR EACH STATEMENT EXECUTE FUNCTION public.track_collection_storage_outbox_usage();
