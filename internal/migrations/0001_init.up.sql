-- 0001_init: DataHub initial schema
-- Verified against the Phase-1 smoke suite (23/23 checks: constraints,
-- triggers, HNSW and cursor indexes, published-version immutability).
-- Source: pg_dump --schema-only of the Phase-1 migrated database
-- (PostgreSQL 18 + pgvector 0.8.x), reordered into dependency order:
-- extension -> tables -> identity defaults -> indexes -> functions ->
-- constraints -> triggers.

CREATE EXTENSION IF NOT EXISTS vector WITH SCHEMA public;

CREATE TABLE public.annotations (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    record_id bigint NOT NULL,
    annotation_type text NOT NULL,
    annotation_key text NOT NULL,
    value jsonb NOT NULL,
    annotator text,
    confidence numeric,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT ck_annotations_confidence CHECK (((confidence >= (0)::numeric) AND (confidence <= (1)::numeric)))
);

CREATE TABLE public.dataset_versions (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    dataset_id uuid NOT NULL,
    version_key text NOT NULL,
    version_number integer NOT NULL,
    status text DEFAULT 'draft'::text NOT NULL,
    author text,
    published_at timestamp with time zone,
    record_count bigint,
    version_checksum character(64),
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT ck_dataset_versions_status CHECK ((status = ANY (ARRAY['draft'::text, 'published'::text, 'archived'::text])))
);

CREATE TABLE public.datasets (
    id uuid DEFAULT gen_random_uuid() NOT NULL,
    dataset_key text NOT NULL,
    name text NOT NULL,
    description text,
    task_type text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL
);

CREATE TABLE public.embeddings (
    id bigint NOT NULL,
    record_id bigint NOT NULL,
    embedding_model text NOT NULL,
    embedding public.vector(384) NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT ck_embeddings_dims CHECK ((public.vector_dims(embedding) = 384))
);

CREATE TABLE public.groups (
    id bigint NOT NULL,
    dataset_id uuid NOT NULL,
    group_key text NOT NULL,
    split text NOT NULL,
    CONSTRAINT ck_groups_split CHECK ((split = ANY (ARRAY['train'::text, 'val'::text, 'test'::text])))
);

CREATE TABLE public.records (
    id bigint NOT NULL,
    version_id uuid NOT NULL,
    external_key text NOT NULL,
    group_key text NOT NULL,
    split text NOT NULL,
    payload jsonb NOT NULL,
    content_hash character(64) NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT ck_records_payload_text CHECK (((jsonb_typeof(payload) = 'object'::text) AND (NOT (jsonb_typeof((payload -> 'text'::text)) IS DISTINCT FROM 'string'::text)) AND (length(TRIM(BOTH FROM (payload ->> 'text'::text))) > 0))),
    CONSTRAINT ck_records_split CHECK ((split = ANY (ARRAY['train'::text, 'val'::text, 'test'::text])))
);

ALTER TABLE public.embeddings ALTER COLUMN id ADD GENERATED ALWAYS AS IDENTITY (
    SEQUENCE NAME public.embeddings_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1
);

ALTER TABLE public.groups ALTER COLUMN id ADD GENERATED ALWAYS AS IDENTITY (
    SEQUENCE NAME public.groups_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1
);

ALTER TABLE public.records ALTER COLUMN id ADD GENERATED ALWAYS AS IDENTITY (
    SEQUENCE NAME public.records_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1
);

ALTER TABLE ONLY public.annotations
    ADD CONSTRAINT pk_annotations PRIMARY KEY (id);

ALTER TABLE ONLY public.dataset_versions
    ADD CONSTRAINT pk_dataset_versions PRIMARY KEY (id);

ALTER TABLE ONLY public.datasets
    ADD CONSTRAINT pk_datasets PRIMARY KEY (id);

ALTER TABLE ONLY public.embeddings
    ADD CONSTRAINT pk_embeddings PRIMARY KEY (id);

ALTER TABLE ONLY public.groups
    ADD CONSTRAINT pk_groups PRIMARY KEY (id);

ALTER TABLE ONLY public.records
    ADD CONSTRAINT pk_records PRIMARY KEY (id);

ALTER TABLE ONLY public.annotations
    ADD CONSTRAINT uq_annotations_annotation_key UNIQUE (annotation_key);

ALTER TABLE ONLY public.dataset_versions
    ADD CONSTRAINT uq_dataset_versions_dataset_id_version_key UNIQUE (dataset_id, version_key);

ALTER TABLE ONLY public.datasets
    ADD CONSTRAINT uq_datasets_dataset_key UNIQUE (dataset_key);

ALTER TABLE ONLY public.embeddings
    ADD CONSTRAINT uq_embeddings_record_id_embedding_model UNIQUE (record_id, embedding_model);

ALTER TABLE ONLY public.groups
    ADD CONSTRAINT uq_groups_dataset_id_group_key UNIQUE (dataset_id, group_key);

ALTER TABLE ONLY public.records
    ADD CONSTRAINT uq_records_version_id_external_key UNIQUE (version_id, external_key);

ALTER TABLE ONLY public.annotations
    ADD CONSTRAINT fk_annotations_record_id FOREIGN KEY (record_id) REFERENCES public.records(id) ON DELETE CASCADE;

ALTER TABLE ONLY public.dataset_versions
    ADD CONSTRAINT fk_dataset_versions_dataset_id FOREIGN KEY (dataset_id) REFERENCES public.datasets(id) ON DELETE CASCADE;

ALTER TABLE ONLY public.embeddings
    ADD CONSTRAINT fk_embeddings_record_id FOREIGN KEY (record_id) REFERENCES public.records(id) ON DELETE CASCADE;

ALTER TABLE ONLY public.groups
    ADD CONSTRAINT fk_groups_dataset_id FOREIGN KEY (dataset_id) REFERENCES public.datasets(id) ON DELETE CASCADE;

ALTER TABLE ONLY public.records
    ADD CONSTRAINT fk_records_version_id FOREIGN KEY (version_id) REFERENCES public.dataset_versions(id) ON DELETE CASCADE;

CREATE INDEX ix_annotations_record_id ON public.annotations USING btree (record_id);

CREATE INDEX ix_dataset_versions_dataset_id ON public.dataset_versions USING btree (dataset_id);

CREATE INDEX ix_embeddings_embedding_hnsw ON public.embeddings USING hnsw (embedding public.vector_cosine_ops);

CREATE INDEX ix_records_group_key ON public.records USING btree (group_key);

CREATE INDEX ix_records_version_split_cursor ON public.records USING btree (version_id, split, created_at DESC, id DESC);

CREATE FUNCTION public.datahub_guard_published_version() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    v_version uuid;
BEGIN
    IF TG_TABLE_NAME = 'records' THEN
        IF TG_OP = 'UPDATE' THEN
            IF datahub_version_is_immutable(NEW.version_id) THEN
                RAISE EXCEPTION 'published version is immutable';
            END IF;
            v_version := OLD.version_id;
        ELSIF TG_OP = 'DELETE' THEN
            v_version := OLD.version_id;
        ELSE  -- INSERT
            v_version := NEW.version_id;
        END IF;
    ELSE
        IF TG_OP = 'UPDATE' THEN
            SELECT r.version_id INTO v_version
            FROM records r
            WHERE r.id = NEW.record_id;
            IF datahub_version_is_immutable(v_version) THEN
                RAISE EXCEPTION 'published version is immutable';
            END IF;
            IF NEW.record_id IS DISTINCT FROM OLD.record_id THEN
                SELECT r.version_id INTO v_version
                FROM records r
                WHERE r.id = OLD.record_id;
            END IF;
        ELSIF TG_OP = 'DELETE' THEN
            SELECT r.version_id INTO v_version
            FROM records r
            WHERE r.id = OLD.record_id;
        ELSE  -- INSERT
            SELECT r.version_id INTO v_version
            FROM records r
            WHERE r.id = NEW.record_id;
        END IF;
    END IF;
    IF datahub_version_is_immutable(v_version) THEN
        RAISE EXCEPTION 'published version is immutable';
    END IF;
    RETURN COALESCE(NEW, OLD);
END;
$$;

CREATE FUNCTION public.datahub_guard_version_status() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF OLD.published_at IS NOT NULL AND NEW.status = 'draft' THEN
        RAISE EXCEPTION 'published version is immutable';
    END IF;
    NEW.updated_at := now();
    RETURN NEW;
END;
$$;

CREATE FUNCTION public.datahub_set_updated_at() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    NEW.updated_at := now();
    RETURN NEW;
END;
$$;

CREATE FUNCTION public.datahub_version_is_immutable(p_version_id uuid) RETURNS boolean
    LANGUAGE sql STABLE
    AS $$
    SELECT EXISTS (
        SELECT 1
        FROM dataset_versions dv
        WHERE dv.id = p_version_id
          AND (dv.status = 'published' OR dv.published_at IS NOT NULL)
    );
$$;

CREATE TRIGGER trg_annotations_published_guard BEFORE INSERT OR DELETE OR UPDATE ON public.annotations FOR EACH ROW EXECUTE FUNCTION public.datahub_guard_published_version();

CREATE TRIGGER trg_dataset_versions_guard BEFORE UPDATE ON public.dataset_versions FOR EACH ROW EXECUTE FUNCTION public.datahub_guard_version_status();

CREATE TRIGGER trg_datasets_set_updated_at BEFORE UPDATE ON public.datasets FOR EACH ROW EXECUTE FUNCTION public.datahub_set_updated_at();

CREATE TRIGGER trg_embeddings_published_guard BEFORE INSERT OR DELETE OR UPDATE ON public.embeddings FOR EACH ROW EXECUTE FUNCTION public.datahub_guard_published_version();

CREATE TRIGGER trg_records_published_guard BEFORE INSERT OR DELETE OR UPDATE ON public.records FOR EACH ROW EXECUTE FUNCTION public.datahub_guard_published_version();
