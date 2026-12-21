SET LOCAL lock_timeout = '10s';

DO $quota$
BEGIN
    IF EXISTS (
        SELECT 1 FROM pg_catalog.pg_class
        WHERE oid = to_regclass('public.fleet_quota_lock') AND relkind = 'r'
    ) THEN
        DROP TABLE public.fleet_quota_lock;
    END IF;
END $quota$;

-- Keep the existing SELECT FOR UPDATE contract. The volatile FROM function
-- holds the transaction lock even if the caller selects only the constant id.
CREATE OR REPLACE VIEW public.fleet_quota_lock AS
    SELECT 1::smallint AS id FROM pg_catalog.pg_advisory_xact_lock(814206120);
REVOKE ALL ON public.fleet_quota_lock FROM PUBLIC;
