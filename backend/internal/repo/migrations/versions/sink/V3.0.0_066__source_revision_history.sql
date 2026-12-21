-- Source history is an immutable, non-executable revision projection. No
-- configuration, endpoint, headers, names, descriptions or credentials persist.
SELECT pg_advisory_xact_lock(814206108);
LOCK TABLE public.uns_meta IN SHARE ROW EXCLUSIVE MODE;

CREATE TABLE IF NOT EXISTS public.uns_source_revision (
 source_id varchar(256) NOT NULL,
 revision bigint NOT NULL CHECK (revision>0),
 protocol varchar(32) NOT NULL,
 origin varchar(32) NOT NULL CHECK (origin IN ('create','mutation','backfill_current')),
 created_at bigint NOT NULL CHECK (created_at>=0),
 format_version integer NOT NULL DEFAULT 1 CHECK (format_version>0),
 fingerprint char(64) NOT NULL CHECK (fingerprint ~ '^[0-9a-f]{64}$'),
 digest char(64) NOT NULL CHECK (digest ~ '^[0-9a-f]{64}$'),
 PRIMARY KEY(source_id,revision)
);
REVOKE ALL ON TABLE public.uns_source_revision FROM PUBLIC;
ALTER TABLE public.uns_source_revision ENABLE ROW LEVEL SECURITY;

CREATE FUNCTION public.uns_source_history_protocol(value text) RETURNS text
LANGUAGE sql IMMUTABLE SET search_path=pg_catalog AS $$
 SELECT CASE WHEN value IN ('http','http-api','http_push','oauth2','mqtt_device','mqtt','sql','modbus',
 'modbus-tcp','modbus-rtu','opcua','bacnet-ip','sap','teamcenter','edge','usb-hid','file-read','edge-sql',
 'open-protocol','s7','ethernet-ip','mc-slmp','fins','ads','iec104','knxnet-ip','snmp','dlt645') THEN value ELSE 'unknown' END
$$;

-- Positive value allowlist: arbitrary strings and numbers are replaced with
-- type markers. Private/free-form subtrees are discarded entirely. The result
-- exists only while hashing; only its SHA-256 is stored. This fingerprint
-- covers the redacted revision, not a recoverable historical connection.
CREATE FUNCTION public.uns_source_history_safe(value jsonb, field text DEFAULT '') RETURNS jsonb
LANGUAGE plpgsql IMMUTABLE SET search_path=pg_catalog AS $$
DECLARE result jsonb;
BEGIN
 CASE jsonb_typeof(value)
 WHEN 'object' THEN
  SELECT COALESCE(jsonb_object_agg(e.key,public.uns_source_history_safe(e.value,e.key)),'{}'::jsonb) INTO result
  FROM jsonb_each(value) e WHERE lower(e.key) NOT IN
   ('credentials','credentialref','headers','endpoint','name','description','extensions','password','token',
    'secret','authorization','privatekey','clientsecret','accesstoken','refreshtoken','ciphertext','parameters');
  RETURN result;
 WHEN 'array' THEN
  SELECT COALESCE(jsonb_agg(public.uns_source_history_safe(e.value,field) ORDER BY e.ordinality),'[]'::jsonb)
   INTO result FROM jsonb_array_elements(value) WITH ORDINALITY e(value,ordinality);
  RETURN result;
 WHEN 'number' THEN
  IF field IN ('schemaVersion','configRevision','timeoutMs','samplingIntervalMs','pollIntervalMs','qos',
   'port','unitId','baudRate','dataBits','stopBits','maxConnections','maxPageSize','maxRows','maxBytes') THEN RETURN value; END IF;
  RETURN '"number"'::jsonb;
 WHEN 'string' THEN
  IF field IN ('adapter','protocol') THEN RETURN to_jsonb(public.uns_source_history_protocol(value#>>'{}')); END IF;
  IF field IN ('role','runtimeLocation','desiredState','securityMode','authentication','tlsMode','byteOrder','wordOrder')
   AND value#>>'{}' IN ('client','server','local','enabled','disabled','None','Sign','SignAndEncrypt',
    'none','basic','bearer','oauth2','verify-full','disable','big','little','ABCD','BADC','CDAB','DCBA') THEN RETURN value; END IF;
  RETURN '"string"'::jsonb;
 ELSE RETURN value;
 END CASE;
END $$;

CREATE FUNCTION public.uns_source_history_fingerprint(data jsonb, deleted boolean) RETURNS text
LANGUAGE sql IMMUTABLE SET search_path=pg_catalog AS $$
 SELECT encode(sha256(convert_to(jsonb_build_array(public.uns_source_history_safe(data),deleted)::text,'UTF8')),'hex')
$$;
CREATE FUNCTION public.uns_source_history_digest(source_id text, revision bigint, protocol text, origin text,
 created_at bigint, format_version integer, fingerprint text) RETURNS text
LANGUAGE sql IMMUTABLE SET search_path=pg_catalog AS $$
 SELECT encode(sha256(convert_to(jsonb_build_array(source_id,revision,protocol,origin,created_at,format_version,fingerprint)::text,'UTF8')),'hex')
$$;

CREATE FUNCTION public.uns_source_history_append(head public.uns_meta, origin text) RETURNS void
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
DECLARE protocol text := public.uns_source_history_protocol(head.data->>'adapter');
 fingerprint text := public.uns_source_history_fingerprint(head.data,head.deleted_at<>0);
 stamp bigint := floor(extract(epoch FROM clock_timestamp())*1000);
 existing public.uns_source_revision;
BEGIN
 IF head.mount_id IS NOT NULL THEN RETURN; END IF;
 SELECT * INTO existing FROM public.uns_source_revision h WHERE h.source_id=head.id AND h.revision=head.revision;
 IF FOUND THEN
  IF existing.fingerprint<>fingerprint OR existing.protocol<>protocol OR existing.format_version<>1 OR
   existing.digest<>public.uns_source_history_digest(existing.source_id,existing.revision,existing.protocol,
    existing.origin,existing.created_at,existing.format_version,existing.fingerprint) THEN
   RAISE EXCEPTION 'Source revision history integrity failure' USING ERRCODE='23514';
  END IF;
  RETURN;
 END IF;
 INSERT INTO public.uns_source_revision(source_id,revision,protocol,origin,created_at,format_version,fingerprint,digest)
 VALUES(head.id,head.revision,protocol,origin,stamp,1,fingerprint,
  public.uns_source_history_digest(head.id,head.revision,protocol,origin,stamp,1,fingerprint));
END $$;
REVOKE ALL ON FUNCTION public.uns_source_history_append(public.uns_meta,text) FROM PUBLIC;

CREATE FUNCTION public.uns_source_history_capture() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
 IF NEW.kind<>'source' OR NEW.mount_id IS NOT NULL THEN RETURN NEW; END IF;
 IF TG_OP='UPDATE' THEN
  IF NEW.id<>OLD.id OR NEW.revision<OLD.revision THEN
   RAISE EXCEPTION 'Source identity and revision cannot move backwards' USING ERRCODE='23514';
  END IF;
  IF NEW.revision=OLD.revision THEN
   IF NEW.data-'credentials' IS DISTINCT FROM OLD.data-'credentials' OR NEW.deleted_at<>OLD.deleted_at THEN
    RAISE EXCEPTION 'Source configuration requires a new revision' USING ERRCODE='23514';
   END IF;
   RETURN NEW;
  END IF;
  PERFORM public.uns_source_history_append(OLD,'backfill_current');
  PERFORM public.uns_source_history_append(NEW,'mutation');
 ELSE
  IF EXISTS(SELECT 1 FROM public.uns_source_revision WHERE source_id=NEW.id) THEN
   RAISE EXCEPTION 'Source identity already has revision history' USING ERRCODE='23514';
  END IF;
  PERFORM public.uns_source_history_append(NEW,CASE WHEN NEW.revision=1 THEN 'create' ELSE 'backfill_current' END);
 END IF;
 RETURN NEW;
END $$;
REVOKE ALL ON FUNCTION public.uns_source_history_capture() FROM PUBLIC;
CREATE TRIGGER uns_source_history_capture AFTER INSERT OR UPDATE ON public.uns_meta
 FOR EACH ROW EXECUTE FUNCTION public.uns_source_history_capture();

CREATE FUNCTION public.uns_source_history_immutable() RETURNS trigger
LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
 RAISE EXCEPTION 'Source revision history is immutable' USING ERRCODE='23514';
END $$;
REVOKE ALL ON FUNCTION public.uns_source_history_immutable() FROM PUBLIC;
CREATE TRIGGER uns_source_history_immutable BEFORE UPDATE OR DELETE ON public.uns_source_revision
 FOR EACH ROW EXECUTE FUNCTION public.uns_source_history_immutable();

-- Record exactly the genuine current revision. Never synthesize revisions 1..N.
SELECT public.uns_source_history_append(m,'backfill_current') FROM public.uns_meta m WHERE m.kind='source' AND m.mount_id IS NULL;

-- The old projection wrote the revision before the connection. A capture must
-- see one complete revision, even for two changes in one enclosing transaction.
CREATE OR REPLACE FUNCTION public.write_source_projection() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP<>'UPDATE' OR NEW.id<>OLD.id THEN RAISE EXCEPTION 'source projection supports updates of existing identity only'; END IF;
 UPDATE public.uns_meta SET data=jsonb_set(data || jsonb_build_object('name',NEW.name,'adapter',NEW.protocol,
  'configRevision',NEW.config_revision,'desiredState',NEW.desired_state),'{config,connection}',NEW.document),
  revision=NEW.revision,updated_at=NEW.updated_at,deleted_at=NEW.deleted_at WHERE kind='source' AND id=OLD.id::text AND revision=OLD.revision;
 IF NOT FOUND THEN RETURN NULL; END IF;
 UPDATE public.uns_meta SET data=data || jsonb_build_object('health',NEW.health,'healthMessage',NEW.health_message,
  'resources',NEW.resources,'lastDataAt',NEW.last_data_at,'checkedAt',NEW.checked_at),
  revision=revision+1,updated_at=NEW.updated_at WHERE kind='source_state' AND id=OLD.id::text;
 RETURN NEW;
END $$;
