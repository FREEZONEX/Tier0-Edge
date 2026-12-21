CREATE OR REPLACE FUNCTION public.lock_data_record_identity() RETURNS trigger
LANGUAGE plpgsql AS $function$
DECLARE
    identities text[];
    lock_key bigint;
BEGIN
    -- Every INSERT locks exactly one identity. UPDATE still takes both
    -- identities in lock-key order to preserve the existing deadlock rules.
    IF TG_OP = 'INSERT' THEN
        IF TG_TABLE_NAME = 'uns_record' THEN
            lock_key := hashtextextended(NEW.collection_id || '/' || NEW.id, 814206109);
        ELSE
            lock_key := hashtextextended(NEW.collection_id || '/' || NEW.record_id, 814206109);
        END IF;
        IF NOT pg_try_advisory_xact_lock(lock_key) THEN
            RAISE EXCEPTION 'UNS record identity is busy; retry the complete transaction'
                USING ERRCODE = '55P03';
        END IF;
        RETURN NEW;
    END IF;

    IF TG_TABLE_NAME = 'uns_record' THEN
        identities := ARRAY[OLD.collection_id || '/' || OLD.id];
        IF TG_OP <> 'DELETE' THEN identities := array_append(identities, NEW.collection_id || '/' || NEW.id); END IF;
    ELSE
        identities := ARRAY[OLD.collection_id || '/' || OLD.record_id];
        IF TG_OP <> 'DELETE' THEN identities := array_append(identities, NEW.collection_id || '/' || NEW.record_id); END IF;
    END IF;
    FOR lock_key IN SELECT DISTINCT hashtextextended(value, 814206109) FROM unnest(identities) AS value ORDER BY 1 LOOP
        -- SQL UPDATE may already hold a tuple lock before a row trigger runs.
        -- Never wait for the application advisory lock in that inverted order:
        -- reject the entire transaction and let the caller retry its intent.
        -- Application writers prelock their full set; these calls are reentrant.
        IF NOT pg_try_advisory_xact_lock(lock_key) THEN
            RAISE EXCEPTION 'UNS record identity is busy; retry the complete transaction'
                USING ERRCODE = '55P03';
        END IF;
    END LOOP;
    IF TG_OP = 'DELETE' THEN RETURN OLD; END IF;
    RETURN NEW;
END
$function$;

CREATE OR REPLACE FUNCTION public.sync_mount_write_guard() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog AS $$
DECLARE
    old_collection text;
    new_collection text;
BEGIN
    -- Only sync receivers set this transaction-local flag. The flag must
    -- still be authorized against the session role before permitting a write.
    IF (CASE WHEN current_setting('public.sync_write', true) = 'on'
            THEN public.sync_write_authorized() ELSE false END) THEN
        IF TG_OP = 'DELETE' THEN RETURN OLD; END IF;
        RETURN NEW;
    END IF;
    IF TG_TABLE_NAME = 'uns_meta' THEN
        IF TG_OP <> 'INSERT' AND OLD.mount_id IS NOT NULL THEN
            RAISE EXCEPTION 'mounted UNS resources are read-only'
                USING ERRCODE='42501', CONSTRAINT='sync_mount_readonly';
        END IF;
        IF TG_OP <> 'DELETE' THEN
            IF NEW.mount_id IS NOT NULL THEN
                RAISE EXCEPTION 'mount ownership is reserved for the sync receiver'
                    USING ERRCODE='42501', CONSTRAINT='sync_mount_readonly';
            END IF;
            IF NEW.kind IN ('directory','topic') AND EXISTS (
                SELECT 1 FROM public.uns_meta p
                WHERE p.kind='directory' AND p.id=NEW.data->>'parentId' AND p.mount_id IS NOT NULL
            ) THEN
                RAISE EXCEPTION 'cannot add or move local resources inside a mounted directory'
                    USING ERRCODE='42501', CONSTRAINT='sync_mount_readonly';
            END IF;
        END IF;
    ELSE
        IF TG_OP <> 'INSERT' THEN old_collection := OLD.collection_id; END IF;
        IF TG_OP <> 'DELETE' THEN new_collection := NEW.collection_id; END IF;
        IF EXISTS (SELECT 1 FROM public.uns_meta c WHERE c.kind='collection'
                   AND c.id IN (old_collection,new_collection) AND c.mount_id IS NOT NULL) THEN
            RAISE EXCEPTION 'mounted Collection records and samples are read-only'
                USING ERRCODE='42501', CONSTRAINT='sync_mount_readonly';
        END IF;
    END IF;
    IF TG_OP = 'DELETE' THEN RETURN OLD; END IF;
    RETURN NEW;
END
$$;
