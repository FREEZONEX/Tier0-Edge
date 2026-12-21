-- Remove storage that was created and retired during the unpublished 3.0
-- cycle. No Backend, worker, trigger, view or script reads or writes it:
-- * the first Edge sync runtime (V3.0.0_007/008) was replaced by the global
--   Collection storage queue, and V3.0.0_045 already dropped its capture
--   trigger and disabled every mount;
-- * Stream events are published after commit instead of through
--   stream_event_outbox, and metadata events no longer use an outbox;
-- * uns_stream_meta_task_archive only held the task rows moved by
--   V3.0.0_015, which replaced an unpublished candidate.
-- Tables that existed in a 2.x release keep their data and are not touched.
SET LOCAL lock_timeout = '10s';

DROP FUNCTION IF EXISTS public.sync_capture_sample();
DROP TABLE IF EXISTS public.sync_outbox;
DROP TABLE IF EXISTS public.sync_sample_capture;
DROP TABLE IF EXISTS public.sync_mapping;
DROP TABLE IF EXISTS public.sync_receipt;
DROP TABLE IF EXISTS public.sync_cursor;
DROP TABLE IF EXISTS public.sync_record_state;
DROP TABLE IF EXISTS public.sync_mount;
DROP SEQUENCE IF EXISTS public.sync_send_sequence;

DROP TABLE IF EXISTS public.stream_event_outbox;
DROP TABLE IF EXISTS public.uns_metadata_event_outbox;
DROP TABLE IF EXISTS public.uns_stream_meta_task_archive;

-- Same protection as V3.0.0_016 without the dropped table names.
CREATE OR REPLACE FUNCTION public.protect_stream_runtime_storage() RETURNS void
LANGUAGE plpgsql SET search_path = pg_catalog AS $function$
DECLARE object record; grantee record; attribute record;
BEGIN
    FOR object IN
        SELECT c.oid,c.relname,c.relowner,c.relacl
        FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
        WHERE n.nspname='public' AND c.relkind IN ('r','p')
          AND (left(c.relname,11)='uns_stream_' OR c.relname IN
            ('stream_receipt','uns_control_invocation'))
    LOOP
        EXECUTE format('REVOKE ALL ON TABLE public.%I FROM PUBLIC CASCADE',object.relname);
        FOR grantee IN
            SELECT DISTINCT r.rolname FROM aclexplode(object.relacl) a
            JOIN pg_roles r ON r.oid=a.grantee WHERE r.oid<>object.relowner
        LOOP
            EXECUTE format('REVOKE ALL ON TABLE public.%I FROM %I CASCADE',object.relname,grantee.rolname);
        END LOOP;
        FOR attribute IN
            SELECT a.attname,a.attacl FROM pg_attribute a
            WHERE a.attrelid=object.oid AND a.attnum>0 AND NOT a.attisdropped AND a.attacl IS NOT NULL
        LOOP
            EXECUTE format('REVOKE ALL (%I) ON TABLE public.%I FROM PUBLIC CASCADE',attribute.attname,object.relname);
            FOR grantee IN
                SELECT DISTINCT r.rolname FROM aclexplode(attribute.attacl) a
                JOIN pg_roles r ON r.oid=a.grantee WHERE r.oid<>object.relowner
            LOOP
                EXECUTE format('REVOKE ALL (%I) ON TABLE public.%I FROM %I CASCADE',attribute.attname,object.relname,grantee.rolname);
            END LOOP;
        END LOOP;
        -- Owner-only execution state, even if a future data-role grant is too broad.
        -- Backend/DBA ownership is the trusted boundary, never a caller-set GUC.
        EXECUTE format('ALTER TABLE public.%I ENABLE ROW LEVEL SECURITY',object.relname);
    END LOOP;
END
$function$;
