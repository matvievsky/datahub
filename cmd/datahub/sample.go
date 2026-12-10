package main

import (
	"context"
	"encoding/csv"
	"fmt"
	"io"
	"math/rand"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/spf13/cobra"

	"github.com/matvievsky/datahub/internal/adapter/postgres"
	"github.com/matvievsky/datahub/internal/application"
	"github.com/matvievsky/datahub/internal/config"
)

// sampleRecord — a record for the sample: canonical annotator_a label (nil
// if absent) — same source as GET /versions/{id}/sample.
type sampleRecord struct {
	ID          int64
	ExternalKey string
	GroupKey    string
	Split       string
	Label       *string
}

// sampleCmd — spec §9.2: reproducible sample (random/stratified) from a
// dataset version. Selection logic — internal/application.RandomSelect /
// StratifiedSelect (largest-remainder quotas) — shared with the HTTP API
// (GET /versions/{id}/sample), not duplicated. Two runs with the same
// --seed/--n/--strategy give a byte-identical result.
//
// Output: CSV id,external_key,group_key,split,label — in selection order;
// totals — to stderr. Stratified: unlabeled records form a separate stratum
// (key "") and get their own quota.
func sampleCmd(cfg config.Config) *cobra.Command {
	var (
		versionKey string
		strategy   string
		n          int
		seed       int64
		out        string
	)
	cmd := &cobra.Command{
		Use:   "sample",
		Short: "Reproducible sample (random/stratified) from a dataset version",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if n < 1 {
				return fmt.Errorf("--n must be >= 1, got %d", n)
			}
			if strategy != "random" && strategy != "stratified" {
				return fmt.Errorf("--strategy must be random or stratified, got %q", strategy)
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), 2*time.Minute)
			defer cancel()
			pool, err := postgres.NewPool(ctx, cfg.DatabaseURL)
			if err != nil {
				return err
			}
			defer pool.Close()

			recs, err := fetchSampleRecords(ctx, pool, versionKey)
			if err != nil {
				return fmt.Errorf("version %q: %w", versionKey, err)
			}
			if len(recs) == 0 {
				return fmt.Errorf("version %q has no records", versionKey)
			}

			rng := rand.New(rand.NewSource(seed))
			var picked []sampleRecord
			if strategy == "stratified" {
				picked = application.StratifiedSelect(recs, n, rng, func(r sampleRecord) *string { return r.Label })
			} else {
				picked = application.RandomSelect(recs, n, rng)
			}

			w, closeOut, err := openOutput(out)
			if err != nil {
				return err
			}
			defer closeOut()
			if err := writeSampleCSV(w, picked); err != nil {
				return err
			}
			fmt.Fprintf(cmd.ErrOrStderr(),
				"version=%s strategy=%s n=%d seed=%d selected=%d of %d\n",
				versionKey, strategy, n, seed, len(picked), len(recs))
			return nil
		},
	}
	cmd.Flags().StringVar(&versionKey, "version", "v1", "dataset version key")
	cmd.Flags().StringVar(&strategy, "strategy", "random", "sampling strategy: random|stratified")
	cmd.Flags().IntVar(&n, "n", 100, "sample size")
	cmd.Flags().Int64Var(&seed, "seed", 42, "fixed sample seed (determinism)")
	cmd.Flags().StringVar(&out, "out", "", "CSV output path (empty — stdout)")
	return cmd
}

// fetchSampleRecords — version records in stable order (ORDER BY id) with
// the canonical annotator_a label (as in the API handler: first label
// annotation by annotation_key). The version is resolved by key in a
// subquery: dataset_versions.id is uuid, no type conversion needed.
func fetchSampleRecords(ctx context.Context, pool *pgxpool.Pool, versionKey string) ([]sampleRecord, error) {
	rows, err := pool.Query(ctx, `
		SELECT r.id, r.external_key, r.group_key, r.split,
		       (SELECT a.value->>'label'
		          FROM annotations a
		         WHERE a.record_id = r.id
		           AND a.annotator = 'annotator_a'
		           AND a.annotation_type = 'label'
		         ORDER BY a.annotation_key
		         LIMIT 1) AS label
		  FROM records r
		 WHERE r.version_id = (SELECT id FROM dataset_versions WHERE version_key = $1)
		 ORDER BY r.id`, versionKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	recs := []sampleRecord{}
	for rows.Next() {
		var r sampleRecord
		if err := rows.Scan(&r.ID, &r.ExternalKey, &r.GroupKey, &r.Split, &r.Label); err != nil {
			return nil, err
		}
		recs = append(recs, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return recs, nil
}

// writeSampleCSV — CSV: header + rows in selection order (determinism:
// the selection order is fixed by the seed, not by map iteration).
func writeSampleCSV(w io.Writer, recs []sampleRecord) error {
	cw := csv.NewWriter(w)
	if err := cw.Write([]string{"id", "external_key", "group_key", "split", "label"}); err != nil {
		return err
	}
	for _, r := range recs {
		label := ""
		if r.Label != nil {
			label = *r.Label
		}
		if err := cw.Write([]string{
			strconv.FormatInt(r.ID, 10), r.ExternalKey, r.GroupKey, r.Split, label,
		}); err != nil {
			return err
		}
	}
	cw.Flush()
	return cw.Error()
}
