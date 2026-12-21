-- Most collector batches fit in the receipt. Only oversized fan-out needs
-- transient parts; each confirmed part is deleted while the RAW is processed.
CREATE TABLE public.uns_stream_batch_notification_part (
    batch_id varchar(128) NOT NULL, stream_id bigint NOT NULL, version_id bigint NOT NULL, entry_id varchar(128) NOT NULL,
    part integer NOT NULL CHECK (part > 0), events bytea NOT NULL,
    PRIMARY KEY (batch_id,stream_id,version_id,entry_id,part),
    FOREIGN KEY (batch_id,stream_id,version_id,entry_id)
        REFERENCES public.uns_stream_batch_receipt (batch_id,stream_id,version_id,entry_id) ON DELETE CASCADE
);
ALTER TABLE public.uns_stream_batch_notification_part ENABLE ROW LEVEL SECURITY;
REVOKE ALL ON public.uns_stream_batch_notification_part FROM PUBLIC;
