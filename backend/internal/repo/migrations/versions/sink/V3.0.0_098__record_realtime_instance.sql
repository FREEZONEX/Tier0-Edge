ALTER TABLE public.uns_record ADD COLUMN IF NOT EXISTS realtime_instance UUID;
ALTER TABLE public.uns_record ALTER COLUMN realtime_instance SET DEFAULT gen_random_uuid();
