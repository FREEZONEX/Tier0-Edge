SELECT pg_advisory_xact_lock(814206108);
DROP INDEX IF EXISTS public.uk_uns_meta_active_name;
CREATE UNIQUE INDEX uk_uns_meta_active_name ON public.uns_meta
 ((CASE WHEN kind IN ('directory','topic') THEN 'namespace' ELSE kind END),
 (CASE WHEN kind='collection' THEN COALESCE(mount_id,NULLIF(origin_node_id,''),'') ELSE '' END),
 (CASE WHEN mount_id IS NOT NULL OR (kind='collection' AND origin_node_id<>'') THEN id ELSE '' END),
 COALESCE(data->>'parentId',''),lower(data->>'name'))
 WHERE deleted_at=0 AND kind IN ('directory','topic','collection','source');
