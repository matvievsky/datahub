ALTER TABLE public.datasets
    ADD COLUMN status text NOT NULL DEFAULT 'active'
    CONSTRAINT ck_datasets_status CHECK (status IN ('active', 'archived'));
