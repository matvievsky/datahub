package application

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/matvievsky/datahub/internal/domain"
)

type DatasetStats struct {
	DatasetID     string         `json:"dataset_id"`
	DatasetStatus string         `json:"dataset_status"`
	Versions      []statsVersion `json:"versions"`
}

func (s *Service) DatasetStatus(ctx context.Context, id string) (string, error) {
	return DatasetStatus(ctx, s.pool, id)
}

func (s *Service) DatasetStats(ctx context.Context, id string) (DatasetStats, error) {
	return GetDatasetStats(ctx, s.pool, id)
}

type splitCounts struct {
	Train int64 `json:"train"`
	Val   int64 `json:"val"`
	Test  int64 `json:"test"`
}

// statsVersion — a version in the GET /datasets/{id}/stats response.
type statsVersion struct {
	VersionKey         string      `json:"version_key"`
	RecordsBySplit     splitCounts `json:"records_by_split"`
	AnnotatedRecords   int64       `json:"annotated_records"`
	AnnotationCoverage float64     `json:"annotation_coverage"`
}

// DatasetStatus returns the current status of an existing dataset.
func DatasetStatus(ctx context.Context, pool *pgxpool.Pool, datasetID string) (string, error) {
	var status string
	err := pool.QueryRow(ctx, `SELECT status FROM datasets WHERE id = $1::uuid`, datasetID).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", &domain.AppError{Code: domain.CodeNotFound, Message: "dataset not found"}
	}
	return status, err
}

// GetDatasetStats returns per-version record counts and annotation coverage in version order.
func GetDatasetStats(ctx context.Context, pool *pgxpool.Pool, datasetID string) (DatasetStats, error) {
	status, err := DatasetStatus(ctx, pool, datasetID)
	if err != nil {
		return DatasetStats{}, err
	}
	rows, err := pool.Query(ctx, `
		SELECT v.version_key,
		       (SELECT count(*) FROM records r WHERE r.version_id = v.id AND r.split = 'train'),
		       (SELECT count(*) FROM records r WHERE r.version_id = v.id AND r.split = 'val'),
		       (SELECT count(*) FROM records r WHERE r.version_id = v.id AND r.split = 'test'),
		       (SELECT count(DISTINCT a.record_id) FROM annotations a
		        JOIN records r2 ON r2.id = a.record_id WHERE r2.version_id = v.id)
		FROM dataset_versions v
		WHERE v.dataset_id = $1::uuid
		ORDER BY v.version_number`, datasetID)
	if err != nil {
		return DatasetStats{}, err
	}

	versions, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (statsVersion, error) {
		var version statsVersion
		counts := &version.RecordsBySplit
		if err := row.Scan(&version.VersionKey, &counts.Train, &counts.Val, &counts.Test, &version.AnnotatedRecords); err != nil {
			return statsVersion{}, err
		}
		total := counts.Train + counts.Val + counts.Test
		if total > 0 {
			version.AnnotationCoverage = float64(version.AnnotatedRecords) / float64(total)
		}
		return version, nil
	})
	if err != nil {
		return DatasetStats{}, err
	}
	return DatasetStats{DatasetID: datasetID, DatasetStatus: status, Versions: versions}, nil
}
