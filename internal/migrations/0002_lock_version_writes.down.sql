CREATE OR REPLACE FUNCTION public.datahub_version_is_immutable(p_version_id uuid)
RETURNS boolean LANGUAGE sql STABLE AS $$
    SELECT EXISTS (
        SELECT 1
        FROM public.dataset_versions dv
        WHERE dv.id = p_version_id
          AND (dv.status = 'published' OR dv.published_at IS NOT NULL)
    );
$$;
