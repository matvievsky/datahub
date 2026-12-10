package main

import (
	"context"
	"encoding/csv"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/spf13/cobra"

	"github.com/matvievsky/datahub/internal/adapter/postgres"
	"github.com/matvievsky/datahub/internal/application"
	"github.com/matvievsky/datahub/internal/config"
)

// splitCmd — spec §9.1: deterministic train/val/test split (80/10/10) by
// group_key. Each group (incident) lands wholly in exactly one split:
// no leakage of similar examples between train/val/test. Algorithm —
// internal/application.AssignSplits (shared with unit tests): fixed
// seed, stable group-key iteration order. Two runs with the same
// input and seed give a byte-identical result (verified via sha256).
//
// Output: CSV group_key,split,records — group keys sorted lexicographically
// (stable output order); per-split totals — to stderr, so stdout
// stays clean CSV. --out — file, otherwise stdout.
func splitCmd(cfg config.Config) *cobra.Command {
	var (
		seed int64
		out  string
	)
	cmd := &cobra.Command{
		Use:   "split",
		Short: "Deterministic train/val/test split (80/10/10) by group_key",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, cancel := context.WithTimeout(cmd.Context(), 2*time.Minute)
			defer cancel()
			pool, err := postgres.NewPool(ctx, cfg.DatabaseURL)
			if err != nil {
				return err
			}
			defer pool.Close()

			groupKeys, counts, err := fetchGroupCounts(ctx, pool)
			if err != nil {
				return fmt.Errorf("load groups: %w", err)
			}
			if len(groupKeys) == 0 {
				return fmt.Errorf("no records in database: run import first")
			}
			assignment := application.AssignSplits(groupKeys, counts, seed)
			totals := assignment.Totals(counts)

			w, closeOut, err := openOutput(out)
			if err != nil {
				return err
			}
			defer closeOut()
			if err := writeSplitCSV(w, assignment, counts); err != nil {
				return err
			}
			fmt.Fprintf(cmd.ErrOrStderr(),
				"groups=%d records=%d | train: %d groups / %d records | val: %d / %d | test: %d / %d | seed=%d\n",
				len(groupKeys), totals.TotalRecords,
				totals.TrainGroups, totals.TrainRecords,
				totals.ValGroups, totals.ValRecords,
				totals.TestGroups, totals.TestRecords,
				seed)
			return nil
		},
	}
	cmd.Flags().Int64Var(&seed, "seed", 42, "fixed split seed (determinism)")
	cmd.Flags().StringVar(&out, "out", "", "CSV output path (empty — stdout)")
	return cmd
}

// fetchGroupCounts — group_key and record count per group (records — the
// counting source: groups without records do not affect the split). Keys
// are already sorted by the query; AssignSplits sorts itself, but the
// stable order from SQL makes the data source explicit.
func fetchGroupCounts(ctx context.Context, pool *pgxpool.Pool) ([]string, map[string]int, error) {
	rows, err := pool.Query(ctx,
		`SELECT group_key, count(*)::int AS n FROM records GROUP BY group_key ORDER BY group_key`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	keys := []string{}
	counts := make(map[string]int)
	for rows.Next() {
		var key string
		var n int
		if err := rows.Scan(&key, &n); err != nil {
			return nil, nil, err
		}
		keys = append(keys, key)
		counts[key] = n
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	return keys, counts, nil
}

// writeSplitCSV — CSV: header + rows sorted by group_key
// (stable output order regardless of map iteration).
func writeSplitCSV(w io.Writer, assignment application.SplitAssignment, counts map[string]int) error {
	keys := make([]string, 0, len(assignment))
	for key := range assignment {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	cw := csv.NewWriter(w)
	if err := cw.Write([]string{"group_key", "split", "records"}); err != nil {
		return err
	}
	for _, key := range keys {
		if err := cw.Write([]string{key, assignment[key], strconv.Itoa(counts[key])}); err != nil {
			return err
		}
	}
	cw.Flush()
	return cw.Error()
}

// openOutput — output file (path != "") or stdout (path == "").
func openOutput(path string) (io.Writer, func(), error) {
	if path == "" {
		return os.Stdout, func() {}, nil
	}
	f, err := os.Create(path)
	if err != nil {
		return nil, nil, fmt.Errorf("create output: %w", err)
	}
	return f, func() { f.Close() }, nil
}
