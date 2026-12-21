CREATE TABLE IF NOT EXISTS public.uns_stream_opcua_acquisition (
    stream_id bigint NOT NULL, version_id bigint NOT NULL, entry_id text NOT NULL,
    source_id bigint NOT NULL, config_revision bigint NOT NULL, observation jsonb NOT NULL,
    PRIMARY KEY (stream_id, version_id, entry_id, source_id)
);
REVOKE ALL ON TABLE public.uns_stream_opcua_acquisition FROM PUBLIC;
ALTER TABLE public.uns_stream_opcua_acquisition ENABLE ROW LEVEL SECURITY;

-- Retain the current and staged release only. Lifecycle writes already fence
-- delayed worker flushes on the owning Stream metadata row.
CREATE FUNCTION public.prune_stream_opcua_acquisition() RETURNS trigger
LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
    IF TG_OP='DELETE' OR NEW.deleted_at<>0 THEN
        DELETE FROM public.uns_stream_opcua_acquisition WHERE stream_id=OLD.id::bigint;
    ELSE
        DELETE FROM public.uns_stream_opcua_acquisition WHERE stream_id=OLD.id::bigint
          AND version_id<>coalesce((NEW.data->>'activeVersion')::bigint,0)
          AND version_id<>coalesce((NEW.data->>'pendingVersion')::bigint,0);
    END IF;
    RETURN NULL;
END $$;
REVOKE ALL ON FUNCTION public.prune_stream_opcua_acquisition() FROM PUBLIC;
CREATE TRIGGER stream_opcua_releases AFTER UPDATE OF data,deleted_at ON public.uns_meta
    FOR EACH ROW WHEN (OLD.kind='stream' AND OLD.data->>'model'='program' AND
        (OLD.deleted_at IS DISTINCT FROM NEW.deleted_at OR
         OLD.data->>'activeVersion' IS DISTINCT FROM NEW.data->>'activeVersion' OR
         OLD.data->>'pendingVersion' IS DISTINCT FROM NEW.data->>'pendingVersion'))
    EXECUTE FUNCTION public.prune_stream_opcua_acquisition();
CREATE TRIGGER stream_opcua_deleted AFTER DELETE ON public.uns_meta
    FOR EACH ROW WHEN (OLD.kind='stream' AND OLD.data->>'model'='program')
    EXECUTE FUNCTION public.prune_stream_opcua_acquisition();
