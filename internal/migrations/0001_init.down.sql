-- Reverse of 0001_init: drop in dependency order.
DROP TABLE IF EXISTS public.embeddings;
DROP TABLE IF EXISTS public.annotations;
DROP TABLE IF EXISTS public.records;
DROP TABLE IF EXISTS public.dataset_versions;
DROP TABLE IF EXISTS public.groups;
DROP TABLE IF EXISTS public.datasets;

DROP FUNCTION IF EXISTS public.datahub_guard_published_version();
DROP FUNCTION IF EXISTS public.datahub_guard_version_status();
DROP FUNCTION IF EXISTS public.datahub_set_updated_at();
DROP FUNCTION IF EXISTS public.datahub_version_is_immutable(uuid);

DROP EXTENSION IF EXISTS vector;
