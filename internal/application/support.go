package application

import (
	"context"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// FormatVector — exported variant of formatVector (importer.go):
// "[v1,v2,...]" text vector literal for the ::vector cast.
// Needed by the HTTP adapter (vector search).
func FormatVector(v []float64) string { return formatVector(v) }

// LoadKnownGroups — exported variant of loadKnownGroups (importer.go):
// canonical group_key → split mapping from the groups table.
// Needed by the HTTP adapter for §5 record-package validation.
func LoadKnownGroups(ctx context.Context, pool *pgxpool.Pool, datasetID pgtype.UUID) (map[string]string, error) {
	return loadKnownGroups(ctx, pool, datasetID)
}
