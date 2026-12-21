-- Only directories predating ownership tracking are candidates for manifest recovery.
UPDATE public.uns_meta SET native_owner_app=NULL
WHERE kind='directory' AND mount_id IS NULL AND native_owner_app='';
CREATE INDEX uns_meta_native_directory_owner ON public.uns_meta(native_owner_app,id)
    WHERE kind='directory' AND native_owner_app<>'';

-- A Namespace restore performed before this guard existed may have left a stale marker.
UPDATE public.uns_meta c SET native_app_trash_revision=0
FROM public.uns_meta app WHERE c.kind='collection' AND c.native_owner_app=app.id
AND app.kind='app' AND app.deleted_at=0 AND c.native_app_trash_revision<>0;
