ALTER TABLE public.uns_collection_storage_receipt
    ADD COLUMN IF NOT EXISTS sample_collection_id varchar(128),
    ADD COLUMN IF NOT EXISTS sample_record_id varchar(128),
    ADD COLUMN IF NOT EXISTS sample_time timestamptz(3);

DO $migration$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint
        WHERE conrelid = 'public.uns_collection_storage_receipt'::regclass
          AND conname = 'uns_collection_storage_receipt_sample_key_complete'
    ) THEN
        ALTER TABLE public.uns_collection_storage_receipt
            ADD CONSTRAINT uns_collection_storage_receipt_sample_key_complete
            CHECK (num_nonnulls(sample_collection_id,sample_record_id,sample_time) IN (0,3));
    END IF;
END
$migration$;
