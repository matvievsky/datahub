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

	"github.com/matvievsky/polygon/internal/adapter/postgres"
	"github.com/matvievsky/polygon/internal/application"
	"github.com/matvievsky/polygon/internal/config"
)

// sampleRecord — запись для выборки: каноническая метка annotator_a (nil, если
// отсутствует) — тот же источник, что у GET /versions/{id}/sample.
type sampleRecord struct {
	ID          int64
	ExternalKey string
	GroupKey    string
	Split       string
	Label       *string
}

// sampleCmd — ТЗ §9.2: воспроизводимая выборка (random/stratified) из версии
// датасета. Логика отбора — internal/application.RandomSelect /
// StratifiedSelect (квоты largest-remainder) — общая с HTTP API
// (GET /versions/{id}/sample), не дублируется. Два запуска с одинаковыми
// --seed/--n/--strategy дают байт-идентичный результат.
//
// Выход: CSV id,external_key,group_key,split,label — в порядке отбора; итоги —
// в stderr. Stratified: записи без метки образуют отдельный страт (ключ "") и
// получают собственную квоту.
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
		Short: "Воспроизводимая выборка (random/stratified) из версии датасета",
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
	cmd.Flags().StringVar(&versionKey, "version", "v1", "ключ версии датасета")
	cmd.Flags().StringVar(&strategy, "strategy", "random", "стратегия выборки: random|stratified")
	cmd.Flags().IntVar(&n, "n", 100, "размер выборки")
	cmd.Flags().Int64Var(&seed, "seed", 42, "фиксированный seed выборки (детерминизм)")
	cmd.Flags().StringVar(&out, "out", "", "путь CSV-выхода (пусто — stdout)")
	return cmd
}

// fetchSampleRecords — записи версии в стабильном порядке (ORDER BY id) с
// канонической меткой annotator_a (как в обработчике API: первая label-
// аннотация по annotation_key). Версия резолвится по ключу подзапросом:
// dataset_versions.id — uuid, преобразование типов не нужно.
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

// writeSampleCSV — CSV: заголовок + строки в порядке отбора (детерминизм:
// порядок отбора фиксируется seed'ом, а не порядком обхода map).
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
