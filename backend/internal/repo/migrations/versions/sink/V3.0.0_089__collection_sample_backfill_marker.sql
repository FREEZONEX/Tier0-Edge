-- Markers, rather than a second hypertable write, track pending recovery.
SET LOCAL lock_timeout = '10s';

CREATE OR REPLACE FUNCTION public.protect_sample_storage_backfill() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, public AS $$
BEGIN
    IF OLD.edge_storage_binding_id IS NOT NULL AND (
        pg_catalog.row_security_active('public.uns_collection_storage_sample_backfill'::pg_catalog.regclass)
        OR EXISTS (
            SELECT 1 FROM public.uns_collection_storage_sample_backfill k
            WHERE k.binding_id=OLD.edge_storage_binding_id AND k.collection_id=OLD.collection_id
              AND k.record_id=OLD.record_id AND k.sample_time=OLD.time AND k.generation=OLD.edge_retention_generation
        )
    ) THEN
        IF TG_OP='DELETE' THEN
            RAISE EXCEPTION 'COLLECTION_STORAGE_BACKFILL_PENDING: Sample is awaiting durable upload' USING ERRCODE='23514';
        END IF;
        IF (NEW.collection_id,NEW.record_id,NEW.time,NEW.data,NEW.quality,NEW.edge_retention_generation,NEW.edge_storage_binding_id)
           IS DISTINCT FROM
           (OLD.collection_id,OLD.record_id,OLD.time,OLD.data,OLD.quality,OLD.edge_retention_generation,OLD.edge_storage_binding_id) THEN
            RAISE EXCEPTION 'COLLECTION_STORAGE_BACKFILL_PENDING: Sample recovery copy is immutable' USING ERRCODE='23514';
        END IF;
    END IF;
    IF TG_OP='DELETE' THEN RETURN OLD; END IF;
    RETURN NEW;
END;
$$;
REVOKE ALL ON FUNCTION public.protect_sample_storage_backfill() FROM PUBLIC;
