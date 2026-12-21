-- Local administrator replay history. No payload replacement or synthetic ACK.
CREATE TABLE IF NOT EXISTS public.uns_collection_storage_repair_audit (
 repair_id uuid PRIMARY KEY,root_event_id varchar(64) NOT NULL,event_id varchar(64) NOT NULL,
 operator varchar(128) NOT NULL,reason text NOT NULL,
 prior_status varchar(32) NOT NULL,prior_error text NOT NULL,prior_scope varchar(16) NOT NULL,
 root_scope varchar(16) NOT NULL,payload jsonb NOT NULL,created_time bigint NOT NULL
);
CREATE INDEX IF NOT EXISTS collection_storage_repair_root ON public.uns_collection_storage_repair_audit(root_event_id,created_time);
CREATE INDEX IF NOT EXISTS collection_storage_repair_event ON public.uns_collection_storage_repair_audit(event_id,created_time);
REVOKE ALL ON public.uns_collection_storage_repair_audit FROM PUBLIC;
ALTER TABLE public.uns_collection_storage_repair_audit ENABLE ROW LEVEL SECURITY;
