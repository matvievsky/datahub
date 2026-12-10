package application

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"sort"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/matvievsky/datahub/internal/domain"
)

// ValidateSplit accepts an empty filter to include all splits.
func ValidateSplit(split string) error {
	if split != "" && !domain.ValidSplits[split] {
		return domain.ValidationError("split must be one of train/val/test")
	}
	return nil
}

// Target shares of the train/val/test splits (80/10/10 guideline).
const (
	SplitTrainPct = 80
	SplitValPct   = 10
	SplitTestPct  = 10
)

// SplitAssignment — deterministic group_key → split mapping
// (train/val/test). Each group belongs wholly to exactly one split.
type SplitAssignment map[string]string

// SplitTotals — group and record counts per split.
type SplitTotals struct {
	TrainGroups  int
	ValGroups    int
	TestGroups   int
	TrainRecords int
	ValRecords   int
	TestRecords  int
	TotalRecords int
}

// LoadSplitGroups counts records across all versions of one dataset.
// An omitted key is unambiguous only when the database contains a single dataset.
func LoadSplitGroups(ctx context.Context, pool *pgxpool.Pool, datasetKey string) ([]string, map[string]int, error) {
	rows, err := pool.Query(ctx, `SELECT id FROM datasets WHERE $1::text = '' OR dataset_key = $1 LIMIT 2`, datasetKey)
	if err != nil {
		return nil, nil, err
	}
	id, err := pgx.CollectExactlyOneRow(rows, pgx.RowTo[pgtype.UUID])
	switch {
	case errors.Is(err, pgx.ErrTooManyRows):
		return nil, nil, fmt.Errorf("multiple datasets found: specify --dataset")
	case errors.Is(err, pgx.ErrNoRows) && datasetKey == "":
		return nil, nil, fmt.Errorf("no datasets found: run import first")
	case errors.Is(err, pgx.ErrNoRows):
		return nil, nil, fmt.Errorf("dataset %q not found", datasetKey)
	case err != nil:
		return nil, nil, err
	}

	rows, err = pool.Query(ctx, `
		SELECT r.group_key, count(*)
		FROM records r JOIN dataset_versions v ON v.id = r.version_id
		WHERE v.dataset_id = $1 GROUP BY r.group_key`, id)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var keys []string
	counts := make(map[string]int)
	for rows.Next() {
		var key string
		var count int
		if err := rows.Scan(&key, &count); err != nil {
			return nil, nil, err
		}
		keys = append(keys, key)
		counts[key] = count
	}
	return keys, counts, rows.Err()
}

// AssignSplits distributes group_keys across train/val/test so record
// counts approach the target 80/10/10 shares.
//
// Guarantees:
//   - each group lands wholly in exactly one split — an incident is not
//     "sprinkled" across train/val/test (no leakage of similar examples);
//   - the result depends only on (group set, records per group, seed):
//     keys are sorted (canonical input order, independent of DB order),
//     the permutation is a seeded PRNG, distribution is greedy by largest
//     deficit (target - assigned; ties prefer train > val > test);
//   - two runs with the same input and seed give a byte-identical result
//     (unit tests + sha256 comparison of CLI output files).
//
// Target record counts use integer arithmetic (total * pct / 100); the
// rounding remainder goes to the test split.
func AssignSplits(groupKeys []string, recordCounts map[string]int, seed int64) SplitAssignment {
	keys := make([]string, len(groupKeys))
	copy(keys, groupKeys)
	sort.Strings(keys) // canonical order: permutation independent of input order
	total := 0
	for _, k := range keys {
		total += recordCounts[k]
	}
	rng := rand.New(rand.NewSource(seed))
	rng.Shuffle(len(keys), func(i, j int) { keys[i], keys[j] = keys[j], keys[i] })

	targetTrain := total * SplitTrainPct / 100
	targetVal := total * SplitValPct / 100
	targetTest := total - targetTrain - targetVal // rounding remainder → test

	targets := [3]int{targetTrain, targetVal, targetTest}
	names := [3]string{"train", "val", "test"}
	assigned := [3]int{}
	out := make(SplitAssignment, len(keys))
	for _, k := range keys {
		best, bestDeficit := 0, targets[0]-assigned[0]
		for i := 1; i < 3; i++ {
			if d := targets[i] - assigned[i]; d > bestDeficit {
				best, bestDeficit = i, d
			}
		}
		out[k] = names[best]
		assigned[best] += recordCounts[k]
	}
	return out
}

// Totals counts groups and records per split.
func (a SplitAssignment) Totals(recordCounts map[string]int) SplitTotals {
	t := SplitTotals{}
	for k, split := range a {
		c := recordCounts[k]
		t.TotalRecords += c
		switch split {
		case "train":
			t.TrainGroups++
			t.TrainRecords += c
		case "val":
			t.ValGroups++
			t.ValRecords += c
		case "test":
			t.TestGroups++
			t.TestRecords += c
		}
	}
	return t
}
