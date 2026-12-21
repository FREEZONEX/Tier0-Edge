-- One source transaction generation per fresh window, or a deduplicated set
-- for saturation pages. No Sample body or per-member identity is indexed.
CREATE OR REPLACE FUNCTION public.collection_window_source_generations(intent jsonb) RETURNS xid8[]
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
WITH top AS (
  SELECT intent->>'generation' AS value,ltrim(intent->>'generation','0') AS normalized
 )
 SELECT CASE WHEN COALESCE(top.value,'')<>''
 THEN CASE WHEN top.value ~ '^[0-9]+$' AND top.normalized<>''
  AND (length(top.normalized)<20 OR (length(top.normalized)=20 AND top.normalized COLLATE "C"<='18446744073709551615'))
  THEN ARRAY[top.normalized::xid8] ELSE '{}'::xid8[] END
 ELSE (SELECT COALESCE(array_agg(DISTINCT generation) FILTER(WHERE generation IS NOT NULL),'{}'::xid8[])
  FROM (SELECT CASE WHEN value ~ '^[0-9]+$' AND normalized<>''
    AND (length(normalized)<20 OR (length(normalized)=20 AND normalized COLLATE "C"<='18446744073709551615'))
    THEN normalized::xid8 END AS generation
   FROM (SELECT value->>'generation' AS value,ltrim(value->>'generation','0') AS normalized FROM jsonb_array_elements(
    CASE WHEN jsonb_typeof(intent->'samples')='array' THEN intent->'samples' ELSE '[]'::jsonb END)) members) safe) END
 FROM top
$$;
REVOKE ALL ON FUNCTION public.collection_window_source_generations(jsonb) FROM PUBLIC;
ALTER TABLE public.uns_collection_storage_window ADD COLUMN IF NOT EXISTS source_generations xid8[]
 GENERATED ALWAYS AS (public.collection_window_source_generations(payload)) STORED;
CREATE INDEX IF NOT EXISTS collection_window_source_generation_lookup
 ON public.uns_collection_storage_window USING gin(source_generations);
