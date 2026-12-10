-- Data writers share this lock until commit. Publishing acquires FOR UPDATE
-- on the same row before reading records or calculating the checksum.
CREATE OR REPLACE FUNCTION public.datahub_version_is_immutable(p_version_id uuid)
RETURNS boolean LANGUAGE sql VOLATILE AS $$
    SELECT COALESCE((
        SELECT dv.status = 'published' OR dv.published_at IS NOT NULL
        FROM public.dataset_versions dv
        WHERE dv.id = p_version_id
        FOR SHARE
    ), false);
$$;
