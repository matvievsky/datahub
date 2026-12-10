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

	"github.com/spf13/cobra"

	"github.com/matvievsky/datahub/internal/adapter/postgres"
	"github.com/matvievsky/datahub/internal/application"
	"github.com/matvievsky/datahub/internal/config"
)

// splitCmd — deterministic train/val/test split (80/10/10) by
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
		seed       int64
		out        string
		datasetKey string
	)
	cmd := &cobra.Command{
		Use:   "split",
		Short: "Deterministic train/val/test split (80/10/10) by group_key",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, cancel := context.WithTimeout(cmd.Context(), 2*time.Minute)
			defer cancel()
			pool, err := postgres.NewPool(ctx, cfg.DatabaseURL)
			if err != nil {
				return err
			}
			defer pool.Close()

			groupKeys, counts, err := application.LoadSplitGroups(ctx, pool, datasetKey)
			if err != nil {
				return fmt.Errorf("load groups: %w", err)
			}
			if len(groupKeys) == 0 {
				return fmt.Errorf("selected dataset has no records")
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
	cmd.Flags().StringVar(&datasetKey, "dataset", "", "dataset key (required when multiple datasets exist)")
	cmd.Flags().StringVar(&out, "out", "", "CSV output path (empty — stdout)")
	return cmd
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
