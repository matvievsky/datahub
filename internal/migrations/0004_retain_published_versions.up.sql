CREATE OR REPLACE FUNCTION public.datahub_guard_version_status() RETURNS trigger
    LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.status = 'published' OR OLD.published_at IS NOT NULL THEN
        IF TG_OP = 'DELETE' OR NEW.status = 'draft' OR NEW.published_at IS NULL THEN
            RAISE EXCEPTION 'published version is immutable';
        END IF;
    END IF;
    IF TG_OP = 'DELETE' THEN
        RETURN OLD;
    END IF;
    NEW.updated_at := now();
    RETURN NEW;
END;
$$;

-- A dataset's ON DELETE CASCADE reaches this trigger before any version
-- it deletes can disappear from the child-row immutability checks.
CREATE TRIGGER trg_dataset_versions_delete_guard
    BEFORE DELETE ON public.dataset_versions
    FOR EACH ROW EXECUTE FUNCTION public.datahub_guard_version_status();
