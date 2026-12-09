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

	"github.com/matvievsky/polygon/internal/adapter/postgres"
	"github.com/matvievsky/polygon/internal/application"
	"github.com/matvievsky/polygon/internal/config"
)

// splitCmd — ТЗ §9.1: детерминированный раздел train/val/test (80/10/10) по
// group_key. Каждая группа (инцидент) целиком попадает ровно в одну выборку:
// между train/val/test нет утечки похожих примеров. Алгоритм —
// internal/application.AssignSplits (общий с юнит-тестами): фиксированный
// seed, стабильный порядок обхода ключей групп. Два запуска с одинаковым
// входом и seed дают байт-идентичный результат (проверено сравнением sha256).
//
// Выход: CSV group_key,split,records — ключи групп отсортированы лексикографически
// (стабильный порядок вывода); итоги по выборкам — в stderr, чтобы stdout
// оставался чистым CSV. --out — файл, иначе stdout.
func splitCmd(cfg config.Config) *cobra.Command {
	var (
		seed int64
		out  string
	)
	cmd := &cobra.Command{
		Use:   "split",
		Short: "Детерминированный раздел train/val/test (80/10/10) по group_key",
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
				"groups=%d records=%d | train: %d групп / %d записей | val: %d / %d | test: %d / %d | seed=%d\n",
				len(groupKeys), totals.TotalRecords,
				totals.TrainGroups, totals.TrainRecords,
				totals.ValGroups, totals.ValRecords,
				totals.TestGroups, totals.TestRecords,
				seed)
			return nil
		},
	}
	cmd.Flags().Int64Var(&seed, "seed", 42, "фиксированный seed раздела (детерминизм)")
	cmd.Flags().StringVar(&out, "out", "", "путь CSV-выхода (пусто — stdout)")
	return cmd
}

// fetchGroupCounts — group_key и число записей на группу (records — источник
// подсчёта: группы без записей на раздел не влияют). Ключи уже отсортированы
// запросом; AssignSplits сортирует сам, но стабильный порядок из SQL делает
// источник данных явным.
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

// writeSplitCSV — CSV: заголовок + строки, отсортированные по group_key
// (стабильный порядок вывода независимо от порядка обхода map).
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

// openOutput — выходной файл (path != "") или stdout (path == "").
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
