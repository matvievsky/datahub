DROP TRIGGER trg_dataset_versions_delete_guard ON public.dataset_versions;

CREATE OR REPLACE FUNCTION public.datahub_guard_version_status() RETURNS trigger
    LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.published_at IS NOT NULL AND NEW.status = 'draft' THEN
        RAISE EXCEPTION 'published version is immutable';
    END IF;
    NEW.updated_at := now();
    RETURN NEW;
END;
$$;
