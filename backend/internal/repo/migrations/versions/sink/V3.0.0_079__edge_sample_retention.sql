-- Add the nullable column before installing the per-write default to avoid a historical table rewrite.
SET LOCAL lock_timeout = '10s';
ALTER TABLE public.uns_sample ADD COLUMN edge_retention_generation xid8;
ALTER TABLE public.uns_sample ALTER COLUMN edge_retention_generation SET DEFAULT
    CASE WHEN COALESCE(current_setting('public.collection_storage_write',true),'') <> ''
         THEN pg_current_xact_id() END;

CREATE FUNCTION public.edge_sample_retention_digest(value jsonb, quality text) RETURNS bytea
    LANGUAGE sql IMMUTABLE PARALLEL SAFE
    RETURN sha256(convert_to(jsonb_build_array(value, quality)::text, 'UTF8'));

CREATE FUNCTION public.prevent_edge_sample_retention_replay() RETURNS trigger
    LANGUAGE plpgsql
    SECURITY DEFINER SET search_path = pg_catalog, public AS $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM public.uns_edge_sample_retention_delivery
         WHERE collection_id=NEW.collection_id AND record_id=NEW.record_id
           AND sample_time=NEW.time AND removed_at IS NOT NULL
    ) THEN
        -- Keep the Sample append contract: replay does not replace an established key.
        RETURN NULL;
    END IF;
    RETURN NEW;
END;
$$;
REVOKE ALL ON FUNCTION public.prevent_edge_sample_retention_replay() FROM PUBLIC;
CREATE TRIGGER zz_edge_sample_retention_replay BEFORE INSERT ON public.uns_sample
    FOR EACH ROW EXECUTE FUNCTION public.prevent_edge_sample_retention_replay();

CREATE FUNCTION public.disable_native_sample_retention() RETURNS void
    LANGUAGE plpgsql AS $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_extension WHERE extname='timescaledb') THEN
        RETURN;
    END IF;
    IF EXISTS (
        SELECT 1 FROM timescaledb_information.jobs
        WHERE hypertable_schema='public' AND hypertable_name='uns_sample' AND proc_name='policy_retention'
    ) THEN
        PERFORM remove_retention_policy('public.uns_sample'::regclass, if_exists=>true);
    END IF;
    IF EXISTS (
        SELECT 1 FROM timescaledb_information.jobs
        WHERE hypertable_schema='public' AND hypertable_name='uns_sample' AND proc_name='policy_retention'
    ) THEN
        RAISE EXCEPTION 'uns_sample native retention remains active';
    END IF;
END;
$$;
REVOKE ALL ON FUNCTION public.disable_native_sample_retention() FROM PUBLIC;

-- Only this installation's adopted Edge policy owns uns_sample expiration.
-- Preserve the existing Timescale conversion/compression behavior and the Center path.
ALTER FUNCTION public.configure_sample_timeseries(integer,integer) RENAME TO configure_sample_timeseries_base;
CREATE FUNCTION public.configure_sample_timeseries(retention_years integer DEFAULT 10, compression_after_days integer DEFAULT 90)
    RETURNS text LANGUAGE plpgsql AS $$
DECLARE
    result text;
BEGIN
    result := public.configure_sample_timeseries_base(retention_years,compression_after_days);
    IF EXISTS (SELECT 1 FROM public.uns_edge_sample_retention_policy WHERE singleton AND adopted) THEN
        PERFORM public.disable_native_sample_retention();
    END IF;
    RETURN result;
END;
$$;
REVOKE ALL ON FUNCTION public.configure_sample_timeseries(integer,integer) FROM PUBLIC;
