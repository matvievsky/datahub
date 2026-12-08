"""SQLAlchemy 2.0 models for the DataHub storage layer.

The Alembic migrations are the single source of truth for the schema; these
models mirror it 1:1 (types, server defaults, constraint names, index
definitions) so ``alembic revision --autogenerate`` stays a no-op in steady
state. Integrity guarantees live in the migrations/PostgreSQL, never in
application-level workarounds.

Schema overview
---------------
datasets          one row per logical dataset (stable external key)
dataset_versions  draft / published / archived snapshots of a dataset
records           one row per imported sample in one version
annotations       expert labels attached to records (stable annotation_key)
embeddings        pgvector(384) representations, one per (record, model)
groups            dataset-level (group_key -> split) registry enforcing the
                  "one group_key has exactly one split across all versions"
                  leak-prevention invariant at the DB level.

Deletion policy: ON DELETE CASCADE down the tree (dataset -> versions ->
records -> annotations/embeddings); a published version's children are
additionally guarded by BEFORE triggers (see migration) so no normal service
operation can mutate or remove them.
"""
from __future__ import annotations

import uuid
from datetime import datetime
from decimal import Decimal
from typing import Any

from pgvector.sqlalchemy import Vector
from sqlalchemy import (
    BigInteger,
    CHAR,
    CheckConstraint,
    DateTime,
    ForeignKey,
    Identity,
    Index,
    Integer,
    Numeric,
    Text,
    Uuid,
    UniqueConstraint,
    text,
)
from sqlalchemy.dialects.postgresql import JSONB
from sqlalchemy.orm import Mapped, mapped_column, relationship

from app.db.base import Base

#: CHECK fragment: the only splits the system understands.
_SPLIT_CHECK = "split IN ('train', 'val', 'test')"


class Dataset(Base):
    """A named collection of dataset versions."""

    __tablename__ = "datasets"

    id: Mapped[uuid.UUID] = mapped_column(
        Uuid(), primary_key=True, server_default=text("gen_random_uuid()")
    )
    dataset_key: Mapped[str] = mapped_column(Text())
    name: Mapped[str] = mapped_column(Text())
    description: Mapped[str | None] = mapped_column(Text())
    task_type: Mapped[str | None] = mapped_column(Text())
    created_at: Mapped[datetime] = mapped_column(
        DateTime(timezone=True), server_default=text("now()")
    )
    updated_at: Mapped[datetime] = mapped_column(
        DateTime(timezone=True), server_default=text("now()")
    )

    versions: Mapped[list[DatasetVersion]] = relationship(
        back_populates="dataset", cascade="save-update, merge", passive_deletes=True
    )
    groups: Mapped[list[Group]] = relationship(
        back_populates="dataset", cascade="save-update, merge", passive_deletes=True
    )

    __table_args__ = (
        UniqueConstraint("dataset_key", name="uq_datasets_dataset_key"),
    )


class DatasetVersion(Base):
    """An immutable-once-published snapshot of a dataset."""

    __tablename__ = "dataset_versions"

    id: Mapped[uuid.UUID] = mapped_column(
        Uuid(), primary_key=True, server_default=text("gen_random_uuid()")
    )
    dataset_id: Mapped[uuid.UUID] = mapped_column(
        Uuid(), ForeignKey("datasets.id", ondelete="CASCADE", name="fk_dataset_versions_dataset_id")
    )
    version_key: Mapped[str] = mapped_column(Text())
    version_number: Mapped[int] = mapped_column(Integer())
    status: Mapped[str] = mapped_column(Text(), server_default=text("'draft'"))
    author: Mapped[str | None] = mapped_column(Text())
    #: Set atomically with status='published' during publish.
    published_at: Mapped[datetime | None] = mapped_column(DateTime(timezone=True))
    #: Frozen at publish time.
    record_count: Mapped[int | None] = mapped_column(BigInteger())
    #: Frozen at publish time: sha256 over sorted (external_key, content_hash).
    version_checksum: Mapped[str | None] = mapped_column(CHAR(64))
    created_at: Mapped[datetime] = mapped_column(
        DateTime(timezone=True), server_default=text("now()")
    )
    updated_at: Mapped[datetime] = mapped_column(
        DateTime(timezone=True), server_default=text("now()")
    )

    dataset: Mapped[Dataset] = relationship(
        back_populates="versions", cascade="save-update, merge", passive_deletes=True
    )
    records: Mapped[list[Record]] = relationship(
        back_populates="version", cascade="save-update, merge", passive_deletes=True
    )

    __table_args__ = (
        UniqueConstraint(
            "dataset_id", "version_key", name="uq_dataset_versions_dataset_id_version_key"
        ),
        CheckConstraint(
            "status IN ('draft', 'published', 'archived')", name="ck_dataset_versions_status"
        ),
        Index("ix_dataset_versions_dataset_id", "dataset_id"),
    )


class Record(Base):
    """One imported sample inside one dataset version."""

    __tablename__ = "records"

    id: Mapped[int] = mapped_column(BigInteger(), Identity(always=True), primary_key=True)
    version_id: Mapped[uuid.UUID] = mapped_column(
        Uuid(), ForeignKey("dataset_versions.id", ondelete="CASCADE", name="fk_records_version_id")
    )
    external_key: Mapped[str] = mapped_column(Text())
    group_key: Mapped[str] = mapped_column(Text())
    split: Mapped[str] = mapped_column(Text())
    #: JSON object that must carry a non-empty string field 'text'.
    payload: Mapped[dict[str, Any]] = mapped_column(JSONB())
    #: sha256 of the canonical JSON {group_key, split, payload}.
    content_hash: Mapped[str] = mapped_column(CHAR(64))
    created_at: Mapped[datetime] = mapped_column(
        DateTime(timezone=True), server_default=text("now()")
    )

    version: Mapped[DatasetVersion] = relationship(
        back_populates="records", cascade="save-update, merge", passive_deletes=True
    )
    annotations: Mapped[list[Annotation]] = relationship(
        back_populates="record", cascade="save-update, merge", passive_deletes=True
    )
    embeddings: Mapped[list[Embedding]] = relationship(
        back_populates="record", cascade="save-update, merge", passive_deletes=True
    )

    __table_args__ = (
        UniqueConstraint(
            "version_id", "external_key", name="uq_records_version_id_external_key"
        ),
        CheckConstraint(_SPLIT_CHECK, name="ck_records_split"),
        # NULL-safe on purpose: PostgreSQL accepts a row when a CHECK
        # expression is NULL, so a missing 'text' key must compare to
        # FALSE explicitly, not to NULL.
        CheckConstraint(
            "jsonb_typeof(payload) = 'object' "
            "AND jsonb_typeof(payload -> 'text') IS NOT DISTINCT FROM 'string' "
            "AND length(trim(payload ->> 'text')) > 0",
            name="ck_records_payload_text",
        ),
        # Keyset pagination: ORDER BY created_at DESC, id DESC (id breaks
        # ties for batch inserts sharing one timestamp).
        Index(
            "ix_records_version_split_cursor",
            "version_id",
            "split",
            text("created_at DESC"),
            text("id DESC"),
        ),
        Index("ix_records_group_key", "group_key"),
    )


class Annotation(Base):
    """One expert annotation attached to a record (stable key)."""

    __tablename__ = "annotations"

    id: Mapped[uuid.UUID] = mapped_column(
        Uuid(), primary_key=True, server_default=text("gen_random_uuid()")
    )
    record_id: Mapped[int] = mapped_column(
        BigInteger(), ForeignKey("records.id", ondelete="CASCADE", name="fk_annotations_record_id")
    )
    annotation_type: Mapped[str] = mapped_column(Text())
    annotation_key: Mapped[str] = mapped_column(Text())
    value: Mapped[dict[str, Any]] = mapped_column(JSONB())
    annotator: Mapped[str | None] = mapped_column(Text())
    confidence: Mapped[Decimal | None] = mapped_column(Numeric())
    created_at: Mapped[datetime] = mapped_column(
        DateTime(timezone=True), server_default=text("now()")
    )

    record: Mapped[Record] = relationship(
        back_populates="annotations", cascade="save-update, merge", passive_deletes=True
    )

    __table_args__ = (
        UniqueConstraint("annotation_key", name="uq_annotations_annotation_key"),
        CheckConstraint("confidence BETWEEN 0 AND 1", name="ck_annotations_confidence"),
        Index("ix_annotations_record_id", "record_id"),
    )


class Embedding(Base):
    """A 384-dim vector representation of a record for one model."""

    __tablename__ = "embeddings"

    id: Mapped[int] = mapped_column(BigInteger(), Identity(always=True), primary_key=True)
    record_id: Mapped[int] = mapped_column(
        BigInteger(), ForeignKey("records.id", ondelete="CASCADE", name="fk_embeddings_record_id")
    )
    embedding_model: Mapped[str] = mapped_column(Text())
    #: The pgvector type already rejects NaN/inf at input; the explicit
    #: dimension CHECK exists because vector(N) does not constrain storage.
    embedding: Mapped[Any] = mapped_column(Vector(384))
    created_at: Mapped[datetime] = mapped_column(
        DateTime(timezone=True), server_default=text("now()")
    )

    record: Mapped[Record] = relationship(
        back_populates="embeddings", cascade="save-update, merge", passive_deletes=True
    )

    __table_args__ = (
        UniqueConstraint(
            "record_id", "embedding_model", name="uq_embeddings_record_id_embedding_model"
        ),
        CheckConstraint("vector_dims(embedding) = 384", name="ck_embeddings_dims"),
        Index(
            "ix_embeddings_embedding_hnsw",
            "embedding",
            postgresql_using="hnsw",
            postgresql_ops={"embedding": "vector_cosine_ops"},
        ),
    )


class Group(Base):
    """Dataset-level registry enforcing one split per group_key.

    The app inserts (dataset_id, group_key, split) when a record is first
    seen in a version; UNIQUE(dataset_id, group_key) makes "first writer
    wins" race-safe, so a conflicting split from a later version is a plain
    unique violation the service maps to 422.
    """

    __tablename__ = "groups"

    id: Mapped[int] = mapped_column(BigInteger(), Identity(always=True), primary_key=True)
    dataset_id: Mapped[uuid.UUID] = mapped_column(
        Uuid(), ForeignKey("datasets.id", ondelete="CASCADE", name="fk_groups_dataset_id")
    )
    group_key: Mapped[str] = mapped_column(Text())
    split: Mapped[str] = mapped_column(Text())

    dataset: Mapped[Dataset] = relationship(
        back_populates="groups", cascade="save-update, merge", passive_deletes=True
    )

    __table_args__ = (
        UniqueConstraint(
            "dataset_id", "group_key", name="uq_groups_dataset_id_group_key"
        ),
        CheckConstraint(_SPLIT_CHECK, name="ck_groups_split"),
    )
