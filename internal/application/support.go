package application

import (
	"context"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// FormatVector — экспортируемый вариант formatVector (importer.go):
// текстовый литерал вектора "[v1,v2,...]" для каста ::vector.
// Нужен HTTP-адаптеру (поиск по вектору).
func FormatVector(v []float64) string { return formatVector(v) }

// LoadKnownGroups — экспортируемый вариант loadKnownGroups (importer.go):
// каноническое соответствие group_key → split из таблицы groups.
// Нужен HTTP-адаптеру для валидации §5 пакета записей.
func LoadKnownGroups(ctx context.Context, pool *pgxpool.Pool, datasetID pgtype.UUID) (map[string]string, error) {
	return loadKnownGroups(ctx, pool, datasetID)
}
