"""create initial datahub schema

Builds the full Phase-1 storage layer from a clean database:

* pgvector extension (idempotent ``CREATE EXTENSION IF NOT EXISTS``);
* six tables with primary/foreign keys, UNIQUE and CHECK constraints
  (splits, payload shape, confidence range, vector dimension);
* indexes: keyset-pagination on records, group_key lookup, HNSW ANN
  index with cosine ops, FK-supporting indexes;
* BEFORE triggers enforcing published-version immutability on
  records/annotations/embeddings (stable error message:
  'published version is immutable') and blocking any attempt to move a
  published version back to 'draft';
* updated_at touch triggers on datasets and dataset_versions.

Integrity rules live in the database on purpose: the service must be able
to rely on them under concurrency (bulk replays, parallel publishes)
without application-level workarounds.

Revision ID: 0339fbda737b
Revises:
Create Date: 2026-12-08 03:37:23.138385

"""
from __future__ import annotations

import sqlalchemy as sa
from alembic import op
from pgvector.sqlalchemy import Vector
from sqlalchemy.dialects.postgresql import JSONB

revision = "0339fbda737b"
down_revision = None
branch_labels = None
depends_on = None

SPLIT_CHECK = "split IN ('train', 'val', 'test')"

# A version is immutable once it has been published: status='published', or
# 'archived' after a publish (published_at was frozen by the publish
# transaction). Never-published drafts/archives stay mutable.
IMMUTABLE_WHERE = (
    "(dv.status = 'published' OR dv.published_at IS NOT NULL)"
)

VERSION_IS_IMMUTABLE_SQL = f"""
CREATE OR REPLACE FUNCTION datahub_version_is_immutable(p_version_id uuid)
RETURNS boolean
LANGUAGE sql
STABLE
AS $$
    SELECT EXISTS (
        SELECT 1
        FROM dataset_versions dv
        WHERE dv.id = p_version_id
          AND {IMMUTABLE_WHERE}
    );
$$;
"""

GUARD_SQL = f"""
CREATE OR REPLACE FUNCTION datahub_guard_published_version()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    v_version uuid;
BEGIN
    IF TG_TABLE_NAME = 'records' THEN
        IF TG_OP = 'UPDATE' THEN
            -- Reject both moving a record INTO a published version and
            -- moving it OUT of one (the latter would change its content).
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
        -- annotations / embeddings: the version is reached through the
        -- owning record.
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
"""

# BEFORE UPDATE on dataset_versions: a version that has been published can
# never move back to 'draft' (that would silently re-open its children),
# and updated_at is kept honest in the same trigger.
VERSION_STATUS_GUARD_SQL = """
CREATE OR REPLACE FUNCTION datahub_guard_version_status()
RETURNS trigger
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
"""

SET_UPDATED_AT_SQL = """
CREATE OR REPLACE FUNCTION datahub_set_updated_at()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    NEW.updated_at := now();
    RETURN NEW;
END;
$$;
"""

TRIGGERS_SQL = """
CREATE TRIGGER trg_records_published_guard
BEFORE INSERT OR UPDATE OR DELETE ON records
FOR EACH ROW EXECUTE FUNCTION datahub_guard_published_version();

CREATE TRIGGER trg_annotations_published_guard
BEFORE INSERT OR UPDATE OR DELETE ON annotations
FOR EACH ROW EXECUTE FUNCTION datahub_guard_published_version();

CREATE TRIGGER trg_embeddings_published_guard
BEFORE INSERT OR UPDATE OR DELETE ON embeddings
FOR EACH ROW EXECUTE FUNCTION datahub_guard_published_version();

-- Single BEFORE UPDATE trigger on dataset_versions: status guard plus
-- updated_at maintenance (the guard function sets NEW.updated_at).
CREATE TRIGGER trg_dataset_versions_guard
BEFORE UPDATE ON dataset_versions
FOR EACH ROW EXECUTE FUNCTION datahub_guard_version_status();

CREATE TRIGGER trg_datasets_set_updated_at
BEFORE UPDATE ON datasets
FOR EACH ROW EXECUTE FUNCTION datahub_set_updated_at();
"""


def upgrade() -> None:
    op.execute("CREATE EXTENSION IF NOT EXISTS vector")

    # ------------------------------------------------------------------
    # datasets
    # ------------------------------------------------------------------
    op.create_table(
        "datasets",
        sa.Column(
            "id", sa.Uuid(), nullable=False,
            server_default=sa.text("gen_random_uuid()"),
        ),
        sa.Column("dataset_key", sa.Text(), nullable=False),
        sa.Column("name", sa.Text(), nullable=False),
        sa.Column("description", sa.Text(), nullable=True),
        sa.Column("task_type", sa.Text(), nullable=True),
        sa.Column(
            "created_at", sa.DateTime(timezone=True), nullable=False,
            server_default=sa.text("now()"),
        ),
        sa.Column(
            "updated_at", sa.DateTime(timezone=True), nullable=False,
            server_default=sa.text("now()"),
        ),
        sa.PrimaryKeyConstraint("id", name="pk_datasets"),
        sa.UniqueConstraint("dataset_key", name="uq_datasets_dataset_key"),
    )

    # ------------------------------------------------------------------
    # dataset_versions
    # ------------------------------------------------------------------
    op.create_table(
        "dataset_versions",
        sa.Column(
            "id", sa.Uuid(), nullable=False,
            server_default=sa.text("gen_random_uuid()"),
        ),
        sa.Column("dataset_id", sa.Uuid(), nullable=False),
        sa.Column("version_key", sa.Text(), nullable=False),
        sa.Column("version_number", sa.Integer(), nullable=False),
        sa.Column("status", sa.Text(), nullable=False, server_default="draft"),
        sa.Column("author", sa.Text(), nullable=True),
        sa.Column("published_at", sa.DateTime(timezone=True), nullable=True),
        sa.Column("record_count", sa.BigInteger(), nullable=True),
        sa.Column("version_checksum", sa.CHAR(64), nullable=True),
        sa.Column(
            "created_at", sa.DateTime(timezone=True), nullable=False,
            server_default=sa.text("now()"),
        ),
        sa.Column(
            "updated_at", sa.DateTime(timezone=True), nullable=False,
            server_default=sa.text("now()"),
        ),
        sa.PrimaryKeyConstraint("id", name="pk_dataset_versions"),
        sa.ForeignKeyConstraint(
            ["dataset_id"], ["datasets.id"],
            name="fk_dataset_versions_dataset_id", ondelete="CASCADE",
        ),
        sa.UniqueConstraint(
            "dataset_id", "version_key",
            name="uq_dataset_versions_dataset_id_version_key",
        ),
        sa.CheckConstraint(
            "status IN ('draft', 'published', 'archived')",
            name="ck_dataset_versions_status",
        ),
    )
    op.create_index(
        "ix_dataset_versions_dataset_id", "dataset_versions", ["dataset_id"]
    )

    # ------------------------------------------------------------------
    # records
    # ------------------------------------------------------------------
    op.create_table(
        "records",
        sa.Column("id", sa.BigInteger(), sa.Identity(always=True), nullable=False),
        sa.Column("version_id", sa.Uuid(), nullable=False),
        sa.Column("external_key", sa.Text(), nullable=False),
        sa.Column("group_key", sa.Text(), nullable=False),
        sa.Column("split", sa.Text(), nullable=False),
        sa.Column("payload", JSONB(), nullable=False),
        sa.Column("content_hash", sa.CHAR(64), nullable=False),
        sa.Column(
            "created_at", sa.DateTime(timezone=True), nullable=False,
            server_default=sa.text("now()"),
        ),
        sa.PrimaryKeyConstraint("id", name="pk_records"),
        sa.ForeignKeyConstraint(
            ["version_id"], ["dataset_versions.id"],
            name="fk_records_version_id", ondelete="CASCADE",
        ),
        sa.UniqueConstraint(
            "version_id", "external_key",
            name="uq_records_version_id_external_key",
        ),
        sa.CheckConstraint(SPLIT_CHECK, name="ck_records_split"),
        sa.CheckConstraint(
            # NULL-safe on purpose: PostgreSQL accepts a row when a CHECK
            # expression is NULL, so a missing 'text' key must compare to
            # FALSE explicitly, not to NULL.
            "jsonb_typeof(payload) = 'object' "
            "AND jsonb_typeof(payload -> 'text') IS NOT DISTINCT FROM 'string' "
            "AND length(trim(payload ->> 'text')) > 0",
            name="ck_records_payload_text",
        ),
    )
    # Keyset pagination: ORDER BY created_at DESC, id DESC. The id
    # tiebreaker is required because batch inserts share a timestamp.
    op.execute(
        "CREATE INDEX ix_records_version_split_cursor "
        "ON records (version_id, split, created_at DESC, id DESC)"
    )
    op.create_index("ix_records_group_key", "records", ["group_key"])

    # ------------------------------------------------------------------
    # annotations
    # ------------------------------------------------------------------
    op.create_table(
        "annotations",
        sa.Column(
            "id", sa.Uuid(), nullable=False,
            server_default=sa.text("gen_random_uuid()"),
        ),
        sa.Column("record_id", sa.BigInteger(), nullable=False),
        sa.Column("annotation_type", sa.Text(), nullable=False),
        sa.Column("annotation_key", sa.Text(), nullable=False),
        sa.Column("value", JSONB(), nullable=False),
        sa.Column("annotator", sa.Text(), nullable=True),
        sa.Column("confidence", sa.Numeric(), nullable=True),
        sa.Column(
            "created_at", sa.DateTime(timezone=True), nullable=False,
            server_default=sa.text("now()"),
        ),
        sa.PrimaryKeyConstraint("id", name="pk_annotations"),
        sa.ForeignKeyConstraint(
            ["record_id"], ["records.id"],
            name="fk_annotations_record_id", ondelete="CASCADE",
        ),
        sa.UniqueConstraint("annotation_key", name="uq_annotations_annotation_key"),
        sa.CheckConstraint(
            "confidence BETWEEN 0 AND 1", name="ck_annotations_confidence"
        ),
    )
    op.create_index("ix_annotations_record_id", "annotations", ["record_id"])

    # ------------------------------------------------------------------
    # embeddings
    # ------------------------------------------------------------------
    op.create_table(
        "embeddings",
        sa.Column("id", sa.BigInteger(), sa.Identity(always=True), nullable=False),
        sa.Column("record_id", sa.BigInteger(), nullable=False),
        sa.Column("embedding_model", sa.Text(), nullable=False),
        sa.Column("embedding", Vector(384), nullable=False),
        sa.Column(
            "created_at", sa.DateTime(timezone=True), nullable=False,
            server_default=sa.text("now()"),
        ),
        sa.PrimaryKeyConstraint("id", name="pk_embeddings"),
        sa.ForeignKeyConstraint(
            ["record_id"], ["records.id"],
            name="fk_embeddings_record_id", ondelete="CASCADE",
        ),
        sa.UniqueConstraint(
            "record_id", "embedding_model",
            name="uq_embeddings_record_id_embedding_model",
        ),
        # vector(N) does not constrain stored dimensions; pgvector itself
        # rejects NaN/inf at input, so finiteness needs no CHECK.
        sa.CheckConstraint("vector_dims(embedding) = 384", name="ck_embeddings_dims"),
    )
    op.execute(
        "CREATE INDEX ix_embeddings_embedding_hnsw "
        "ON embeddings USING hnsw (embedding vector_cosine_ops)"
    )

    # ------------------------------------------------------------------
    # groups: dataset-level (group_key -> split) registry.
    # UNIQUE(dataset_id, group_key) makes "first writer wins" race-safe:
    # a record with the same group_key but a different split in a later
    # version produces a unique violation, which the service maps to 422.
    # ------------------------------------------------------------------
    op.create_table(
        "groups",
        sa.Column("id", sa.BigInteger(), sa.Identity(always=True), nullable=False),
        sa.Column("dataset_id", sa.Uuid(), nullable=False),
        sa.Column("group_key", sa.Text(), nullable=False),
        sa.Column("split", sa.Text(), nullable=False),
        sa.PrimaryKeyConstraint("id", name="pk_groups"),
        sa.ForeignKeyConstraint(
            ["dataset_id"], ["datasets.id"],
            name="fk_groups_dataset_id", ondelete="CASCADE",
        ),
        sa.UniqueConstraint(
            "dataset_id", "group_key", name="uq_groups_dataset_id_group_key"
        ),
        sa.CheckConstraint(SPLIT_CHECK, name="ck_groups_split"),
    )

    # ------------------------------------------------------------------
    # triggers: published-version immutability + updated_at maintenance
    # ------------------------------------------------------------------
    op.execute(VERSION_IS_IMMUTABLE_SQL)
    op.execute(GUARD_SQL)
    op.execute(VERSION_STATUS_GUARD_SQL)
    op.execute(SET_UPDATED_AT_SQL)
    op.execute(TRIGGERS_SQL)


def downgrade() -> None:
    # Drop the tables first: the triggers on them reference the guard/touch
    # functions, which are only droppable once those triggers are gone.
    op.drop_table("groups")
    op.drop_table("embeddings")
    op.drop_table("annotations")
    op.drop_table("records")
    op.drop_table("dataset_versions")
    op.drop_table("datasets")

    op.execute("DROP FUNCTION IF EXISTS datahub_set_updated_at()")
    op.execute("DROP FUNCTION IF EXISTS datahub_guard_version_status()")
    op.execute("DROP FUNCTION IF EXISTS datahub_guard_published_version()")
    op.execute("DROP FUNCTION IF EXISTS datahub_version_is_immutable(uuid)")
    # Note: the pgvector extension is intentionally kept -- it is a shared,
    # idempotent database object, and other schemas may depend on it.
