package application

import (
	"context"
	"fmt"
	"math/rand"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// CanonicalLabelSQL selects the nullable canonical label for a record aliased as r.
const CanonicalLabelSQL = `(SELECT a.value->>'label' FROM annotations a
	WHERE a.record_id = r.id AND a.annotator = 'annotator_a' AND a.annotation_type = 'label'
	ORDER BY a.annotation_key LIMIT 1)`

const sampleRecordsSQL = ` FROM records r WHERE r.version_id = $1 AND ($2::text = '' OR r.split = $2)`
const stratumSQL = `COALESCE(` + CanonicalLabelSQL + `, '') COLLATE "C"`

// SampleRecordIDs returns record IDs in seeded sample order. The caller uses
// the same repeatable-read transaction for selection and payload retrieval.
func SampleRecordIDs(ctx context.Context, tx pgx.Tx, versionID pgtype.UUID, split string, n int, strategy string, seed int64) ([]int64, error) {
	if n < 0 || (strategy != "random" && strategy != "stratified") {
		return nil, fmt.Errorf("invalid sample size %d or strategy %q", n, strategy)
	}
	var total int
	if err := tx.QueryRow(ctx, "SELECT count(*)"+sampleRecordsSQL, versionID, split).Scan(&total); err != nil {
		return nil, err
	}
	take := min(n, total)
	if take == 0 {
		return []int64{}, nil
	}

	rng := rand.New(rand.NewSource(seed))
	order := "r.id"
	var positions []int
	var err error
	if strategy == "stratified" && take < total {
		positions, err = stratifiedPositions(ctx, tx, versionID, split, take, total, rng)
		order = stratumSQL + ", r.id"
	} else {
		positions, err = shufflePrefix(ctx, rng, total, take)
	}
	if err != nil {
		return nil, err
	}

	rows, err := tx.Query(ctx, `
		WITH ranked AS (
			SELECT r.id, row_number() OVER (ORDER BY `+order+`) - 1 AS position`+sampleRecordsSQL+`
		)
		SELECT ranked.id
		FROM unnest($3::bigint[]) WITH ORDINALITY AS chosen(position, ord)
		JOIN ranked USING (position)
		ORDER BY chosen.ord`, versionID, split, positions)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[int64])
}

func stratifiedPositions(ctx context.Context, tx pgx.Tx, versionID pgtype.UUID, split string, take, total int, rng *rand.Rand) ([]int, error) {
	// Each stratum occupies a contiguous range in (label, record ID) order.
	// Allocate the largest remainders by label, then consume RNG draws in the
	// order in which the strata first occur in the original ID-ordered input.
	rows, err := tx.Query(ctx, `
		WITH population AS (
			SELECT r.id, `+stratumSQL+` AS label`+sampleRecordsSQL+`
		), sizes AS (
			SELECT label, count(*) AS size, min(id) AS first_id
			FROM population GROUP BY label
		), quotas AS (
			SELECT label, size, first_id,
			       (sum(size) OVER (ORDER BY label) - size)::bigint AS first_position,
			       div(size::numeric * $3::bigint, $4::bigint)::bigint AS base_quota,
			       mod(size::numeric * $3::bigint, $4::bigint) AS remainder
			FROM sizes
		)
		SELECT size, first_position, base_quota +
		       (row_number() OVER (ORDER BY remainder DESC, label) <= $3::bigint - sum(base_quota) OVER ())::int
		FROM quotas ORDER BY first_id`, versionID, split, take, total)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	positions := make([]int, 0, take)
	for rows.Next() {
		var size, first, quota int
		if err := rows.Scan(&size, &first, &quota); err != nil {
			return nil, err
		}
		prefix, err := shufflePrefix(ctx, rng, size, quota)
		if err != nil {
			return nil, err
		}
		for _, local := range prefix {
			positions = append(positions, first+local)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rng.Shuffle(len(positions), func(i, j int) { positions[i], positions[j] = positions[j], positions[i] })
	return positions, nil
}
