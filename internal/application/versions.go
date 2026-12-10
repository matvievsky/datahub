package application

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/matvievsky/datahub/internal/domain"
)

type VersionRef struct {
	ID        pgtype.UUID
	DatasetID pgtype.UUID
	Status    string
}

func (s *Service) ResolveVersion(ctx context.Context, id string) (VersionRef, error) {
	var ref VersionRef
	err := s.pool.QueryRow(ctx,
		`SELECT id, dataset_id, status FROM dataset_versions WHERE id = $1::uuid`, id).
		Scan(&ref.ID, &ref.DatasetID, &ref.Status)
	if errors.Is(err, pgx.ErrNoRows) {
		return VersionRef{}, &domain.AppError{Code: domain.CodeNotFound, Message: "version not found"}
	}
	return ref, err
}

func (s *Service) ResolveEditableVersion(ctx context.Context, id string) (VersionRef, error) {
	ref, err := s.ResolveVersion(ctx, id)
	if err != nil {
		return VersionRef{}, err
	}
	if ref.Status != "draft" {
		return VersionRef{}, &domain.AppError{Code: domain.CodeConflict,
			Message: fmt.Sprintf("version is not editable in status %q; published versions are immutable", ref.Status)}
	}
	return ref, nil
}

type VersionInput = struct {
	VersionKey    string `json:"version_key"`
	VersionNumber int    `json:"version_number"`
	Author        string `json:"author"`
}

type CreatedVersion struct {
	Author        string `json:"author"`
	DatasetID     string `json:"dataset_id"`
	ID            string `json:"id"`
	Status        string `json:"status"`
	VersionKey    string `json:"version_key"`
	VersionNumber int    `json:"version_number"`
}

func (s *Service) CreateVersion(ctx context.Context, datasetID string, input VersionInput) (CreatedVersion, error) {
	if strings.TrimSpace(input.VersionKey) == "" {
		return CreatedVersion{}, domain.ValidationError("version_key is required")
	}
	if input.VersionNumber < 1 {
		return CreatedVersion{}, domain.ValidationError("version_number must be >= 1")
	}
	if input.VersionNumber > math.MaxInt32 {
		return CreatedVersion{}, domain.ValidationError("version_number must be <= %d", math.MaxInt32)
	}
	version := CreatedVersion{DatasetID: datasetID}
	err := s.pool.QueryRow(ctx,
		`INSERT INTO dataset_versions (dataset_id, version_key, version_number, status, author)
		 VALUES ($1::uuid, $2, $3, 'draft', $4)
		 RETURNING id::text, version_key, version_number, status, author`,
		datasetID, input.VersionKey, input.VersionNumber, input.Author).
		Scan(&version.ID, &version.VersionKey, &version.VersionNumber, &version.Status, &version.Author)
	return version, err
}

type DatasetVersions struct {
	DatasetID string        `json:"dataset_id"`
	Versions  []versionItem `json:"versions"`
}

// versionItem — a version in the GET /datasets/{id}/versions response.
type versionItem struct {
	ID              string             `json:"id"`
	DatasetID       string             `json:"dataset_id"`
	VersionKey      string             `json:"version_key"`
	VersionNumber   int                `json:"version_number"`
	Status          string             `json:"status"`
	Author          string             `json:"author"`
	RecordCount     int64              `json:"record_count"`
	VersionChecksum string             `json:"version_checksum"`
	PublishedAt     pgtype.Timestamptz `json:"published_at"`
	CreatedAt       time.Time          `json:"created_at"`
}

func (s *Service) ListVersions(ctx context.Context, datasetID, status string) (DatasetVersions, error) {
	if _, err := DatasetStatus(ctx, s.pool, datasetID); err != nil {
		return DatasetVersions{}, err
	}
	args := []any{datasetID}
	where := "dataset_id = $1::uuid"
	switch status {
	case "":
	case "draft", "published", "archived":
		where += " AND status = $2"
		args = append(args, status)
	default:
		return DatasetVersions{}, domain.ValidationError("status must be one of draft/published/archived")
	}
	rows, err := s.pool.Query(ctx, fmt.Sprintf(`SELECT id::text, dataset_id::text, version_key, version_number, status, author,
		COALESCE(record_count, 0), COALESCE(version_checksum, ''), published_at, created_at
		FROM dataset_versions WHERE %s ORDER BY version_number`, where), args...)
	if err != nil {
		return DatasetVersions{}, err
	}
	versions, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (versionItem, error) {
		var item versionItem
		err := row.Scan(&item.ID, &item.DatasetID, &item.VersionKey, &item.VersionNumber, &item.Status,
			&item.Author, &item.RecordCount, &item.VersionChecksum, &item.PublishedAt, &item.CreatedAt)
		return item, err
	})
	return DatasetVersions{DatasetID: datasetID, Versions: versions}, err
}

func (s *Service) PublishVersion(ctx context.Context, id string) (VersionState, error) {
	ref, err := s.ResolveVersion(ctx, id)
	if err != nil {
		return VersionState{}, err
	}
	return PublishVersion(ctx, s.pool, ref.ID)
}

type VersionChecksum struct {
	RecordCount     int64  `json:"record_count"`
	Status          string `json:"status"`
	VersionChecksum string `json:"version_checksum"`
	VersionKey      string `json:"version_key"`
}

func (s *Service) GetVersionChecksum(ctx context.Context, id string) (VersionChecksum, error) {
	var checksum VersionChecksum
	err := s.pool.QueryRow(ctx,
		`SELECT version_key, status, COALESCE(record_count, 0), COALESCE(version_checksum, '')
		 FROM dataset_versions WHERE id = $1::uuid`, id).
		Scan(&checksum.VersionKey, &checksum.Status, &checksum.RecordCount, &checksum.VersionChecksum)
	if errors.Is(err, pgx.ErrNoRows) {
		return VersionChecksum{}, &domain.AppError{Code: domain.CodeNotFound, Message: "version not found"}
	}
	return checksum, err
}
