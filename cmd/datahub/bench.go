package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/spf13/cobra"

	"github.com/matvievsky/polygon/internal/adapter/postgres"
	"github.com/matvievsky/polygon/internal/application"
	"github.com/matvievsky/polygon/internal/config"
	"github.com/matvievsky/polygon/internal/domain"
)

// protectedBenchDBs — базы, в которых `datahub bench` запускать ЗАПРЕЩЕНО:
// каноническая dev-БД и тестовая БД содержат состояние, которое нельзя
// видоизменять, а бенчмарки пишут синтетические пакеты записей.
var protectedBenchDBs = map[string]bool{
	"datahub":      true,
	"datahub_test": true,
	"postgres":     true,
	"template0":    true,
	"template1":    true,
}

const (
	// benchANNQuery — нефильтрованный Top-K cosine-поиск по всей таблице
	// embeddings (тот же оператор и форма, что в HTTP-обработчике search,
	// но без JOIN records).
	benchANNQuery = "SELECT id, 1 - (embedding <=> $1::vector) AS score FROM embeddings ORDER BY embedding <=> $1::vector LIMIT $2"

	// benchExactQuery — эталон точного поиска для recall@K: brute force
	// (в транзакции SET enable_indexscan=off план вырождается в seq scan
	// + top-N sort, т.е. индекс гарантированно не используется).
	benchExactQuery = "SELECT id FROM embeddings ORDER BY embedding <=> $1::vector LIMIT $2"

	// benchFilteredQuery — ANN с фильтром формы HTTP-обработчика:
	// embedding_model + version_id + split (JOIN records).
	benchFilteredQuery = "SELECT e.id, 1 - (e.embedding <=> $1::vector) AS score " +
		"FROM embeddings e JOIN records r ON r.id = e.record_id " +
		"WHERE e.embedding_model = $2 AND r.version_id = $3 AND r.split = $4 " +
		"ORDER BY e.embedding <=> $1::vector LIMIT $5"

	// benchFilteredTinyQuery — то же + очень селективный фильтр group_key
	// (строка в группах по Few; демонстрация «фильтрация оставила <K»).
	benchFilteredTinyQuery = "SELECT e.id, 1 - (e.embedding <=> $1::vector) AS score " +
		"FROM embeddings e JOIN records r ON r.id = e.record_id " +
		"WHERE e.embedding_model = $2 AND r.version_id = $3 AND r.split = $4 AND r.group_key = $5 " +
		"ORDER BY e.embedding <=> $1::vector LIMIT $6"

	// benchFilteredSplitQuery — фильтр по split без версии: составной
	// индекс (version_id, split) не может быть использован целиком.
	benchFilteredSplitQuery = "SELECT e.id, 1 - (e.embedding <=> $1::vector) AS score " +
		"FROM embeddings e JOIN records r ON r.id = e.record_id " +
		"WHERE e.embedding_model = $2 AND r.split = $3 " +
		"ORDER BY e.embedding <=> $1::vector LIMIT $4"
)

// benchOpts — параметры прогона бенчмарков.
type benchOpts struct {
	Queries    int
	TopK       int
	BulkSize   int
	BulkIters  int
	BulkWarmup int
	ANNPasses  int
	EFList     string
}

// benchQuerier — подмножество методов pgx, используемое секциями бенча;
// реализуют *pgxpool.Pool и *pgxpool.Conn (выделенное соединение нужно
// для session-level SET hnsw.* при прогоне по ef_search).
type benchQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// benchCmd — бенчмарки производительности (Фаза 5, ТЗ §13). Работают по
// одноразовой БД (make bench-setup создаёт datahub_bench и импортирует
// bench-датасет); запуск против канонической dev-БД или тестовой БД
// запрещён (guardBenchDSN).
func benchCmd(cfg config.Config) *cobra.Command {
	opts := benchOpts{
		Queries: 50, TopK: 10, BulkSize: 10000, BulkIters: 25, BulkWarmup: 3,
		ANNPasses: 4, EFList: "10,40,100,400",
	}
	cmd := &cobra.Command{
		Use:   "bench",
		Short: "Performance benchmarks (bulk ingest, ANN recall, HNSW tuning) on a throwaway DB",
		Long: `Performance benchmarks (Phase 5).

Runs against a THROWAWAY database (make bench-setup creates datahub_bench
and imports the 100k-record bench dataset); refuses to run against the
canonical dev (datahub) or test (datahub_test) databases.

Sections (all of them by default, or pick one):
  ann    Top-K cosine ANN latency (p50/p95, cold+warm) + recall@10 vs exact brute force
  hnsw   hnsw.ef_search sweep (latency + recall) and filtered-ANN behaviour (plans, <K)
  bulk   bulk ingest of N-record packages through the application layer (p50/p95)

Methodology: pgx queries mirroring the importer / HTTP handler; percentile =
nearest-rank over sorted samples; ANN pass 1 is reported as cold (the HNSW
index is not cached yet), the remaining passes as warm.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runBenchSuite(cmd, cfg, opts, "ann", "hnsw", "bulk")
		},
	}
	f := cmd.PersistentFlags()
	f.IntVar(&opts.Queries, "queries", opts.Queries, "number of query vectors for ANN/recall")
	f.IntVar(&opts.TopK, "top-k", opts.TopK, "Top-K for ANN queries")
	f.IntVar(&opts.BulkSize, "bulk-size", opts.BulkSize, "records per bulk package")
	f.IntVar(&opts.BulkIters, "bulk-iters", opts.BulkIters, "measured bulk iterations (>=20 recommended)")
	f.IntVar(&opts.BulkWarmup, "bulk-warmup", opts.BulkWarmup, "discarded warmup bulk iterations")
	f.IntVar(&opts.ANNPasses, "ann-passes", opts.ANNPasses, "measured ANN passes; pass 1 is reported as cold")
	f.StringVar(&opts.EFList, "ef-search", opts.EFList, "comma-separated hnsw.ef_search values for the sweep")

	section := func(use, short string, which ...string) *cobra.Command {
		return &cobra.Command{
			Use:   use,
			Short: short,
			Args:  cobra.NoArgs,
			RunE: func(c *cobra.Command, _ []string) error {
				return runBenchSuite(c, cfg, opts, which...)
			},
		}
	}
	cmd.AddCommand(
		section("ann", "ANN latency + recall@10 vs exact search", "ann"),
		section("hnsw", "ef_search sweep + filtered ANN behaviour", "hnsw"),
		section("bulk", "bulk ingest latency (p50/p95)", "bulk"),
	)
	return cmd
}

func runBenchSuite(cmd *cobra.Command, cfg config.Config, opts benchOpts, sections ...string) error {
	ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Minute)
	defer cancel()
	if err := guardBenchDSN(cfg.DatabaseURL); err != nil {
		return err
	}
	pool, err := postgres.NewPool(ctx, cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("%w — hint: run `make bench-setup` to create and populate the bench database", err)
	}
	defer pool.Close()

	w := cmd.OutOrStdout()
	info, err := benchServerInfo(ctx, pool)
	if err != nil {
		return err
	}
	fmt.Fprint(w, info)

	corpus, err := fetchBenchCorpus(ctx, pool)
	if err != nil {
		return err
	}
	if corpus.records < 1000 || corpus.embeddings < 1000 {
		return fmt.Errorf("bench database looks empty (records=%d, embeddings=%d) — run `make bench-setup` first", corpus.records, corpus.embeddings)
	}
	fmt.Fprintf(w, "corpus: records=%d embeddings=%d\n", corpus.records, corpus.embeddings)

	for _, section := range sections {
		var err error
		switch section {
		case "ann":
			err = benchANNSection(ctx, w, pool, opts, corpus)
		case "hnsw":
			err = benchHNSWSection(ctx, w, pool, opts, corpus)
		case "bulk":
			err = benchBulkSection(ctx, w, pool, opts)
		default:
			err = fmt.Errorf("unknown bench section %q", section)
		}
		if err != nil {
			return fmt.Errorf("%s: %w", section, err)
		}
	}
	return nil
}

// guardBenchDSN запрещает бенчи против канонической dev-БД и тестовой БД.
func guardBenchDSN(dsn string) error {
	u, err := url.Parse(dsn)
	if err != nil {
		return fmt.Errorf("parse DSN: %w", err)
	}
	db := strings.TrimPrefix(u.Path, "/")
	if db == "" {
		db = u.User.Username()
	}
	if protectedBenchDBs[db] {
		return fmt.Errorf("refusing to run benchmarks against protected database %q — use a throwaway one (make bench-setup creates datahub_bench)", db)
	}
	return nil
}

type benchCorpus struct {
	records    int64
	embeddings int64
}

func fetchBenchCorpus(ctx context.Context, pool *pgxpool.Pool) (benchCorpus, error) {
	var c benchCorpus
	err := pool.QueryRow(ctx, "SELECT (SELECT count(*) FROM records), (SELECT count(*) FROM embeddings)").Scan(&c.records, &c.embeddings)
	return c, err
}

// benchServerInfo печатает версию сервера и конфигурацию PostgreSQL / HNSW,
// на которых выполнялись замеры (для отчёта BENCH.md). GUC hnsw.* видны
// только после того, как на соединении загружена библиотека pgvector,
// поэтому первым выполняется векторный запрос.
func benchServerInfo(ctx context.Context, pool *pgxpool.Pool) (string, error) {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return "", err
	}
	defer conn.Release()
	var dims int
	if err := conn.QueryRow(ctx, "SELECT vector_dims('[0,0,0]'::vector)").Scan(&dims); err != nil {
		return "", err
	}
	var sb strings.Builder
	var version string
	if err := conn.QueryRow(ctx, "SELECT version()").Scan(&version); err != nil {
		return "", err
	}
	sb.WriteString("\n== server & configuration ==\n" + strings.TrimSpace(version) + "\n")
	for _, guc := range []string{
		"shared_buffers", "work_mem", "maintenance_work_mem", "effective_cache_size",
		"max_connections", "random_page_cost", "synchronous_commit", "wal_buffers",
		"hnsw.ef_search", "hnsw.iterative_scan", "hnsw.max_scan_tuples", "hnsw.scan_mem_multiplier",
	} {
		var v string
		if err := conn.QueryRow(ctx, "SHOW "+guc).Scan(&v); err != nil {
			return "", fmt.Errorf("SHOW %s: %w", guc, err)
		}
		sb.WriteString(fmt.Sprintf("%-28s %s\n", guc, v))
	}
	var ext string
	if err := conn.QueryRow(ctx, "SELECT extversion FROM pg_extension WHERE extname = 'vector'").Scan(&ext); err != nil {
		return "", err
	}
	sb.WriteString(fmt.Sprintf("%-28s %s\n", "pgvector", ext))
	var idx string
	if err := conn.QueryRow(ctx, "SELECT indexdef FROM pg_indexes WHERE indexname = 'ix_embeddings_embedding_hnsw'").Scan(&idx); err != nil {
		return "", err
	}
	sb.WriteString("hnsw_index                   " + idx + "\n")
	return sb.String(), nil
}

// sampleBenchQueries детерминированно выбирает query-векторы из корпуса:
// embeddings с id, кратным stride (запросы — точки того же пространства;
// стандартный подход для синтетических ANN-бенчмарков, recall считается
// против точного поиска по тому же корпусу).
func sampleBenchQueries(ctx context.Context, pool *pgxpool.Pool, n int, corpus benchCorpus) ([][]float64, error) {
	stride := int(corpus.embeddings) / n
	if stride < 1 {
		stride = 1
	}
	rows, err := pool.Query(ctx, fmt.Sprintf(
		"SELECT embedding::text FROM embeddings WHERE id %% %d = 0 ORDER BY id LIMIT %d", stride, n))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([][]float64, 0, n)
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		v, err := parseBenchVectorText(s)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func parseBenchVectorText(s string) ([]float64, error) {
	s = strings.Trim(s, "[]")
	if s == "" {
		return nil, errors.New("empty vector text")
	}
	parts := strings.Split(s, ",")
	v := make([]float64, len(parts))
	for i, p := range parts {
		f, err := strconv.ParseFloat(strings.TrimSpace(p), 64)
		if err != nil {
			return nil, fmt.Errorf("parse vector component %d: %w", i, err)
		}
		v[i] = f
	}
	return v, nil
}

// benchExactTopK рассчитывает эталон точного поиска (brute force): seq scan
// + сортировка по расстоянию, с отключёнными index scan внутри транзакции,
// чтобы планировщик гарантированно не использовал HNSW. Возвращает top-K id
// на каждый запрос, латентности и EXPLAIN-план первого запроса.
func benchExactTopK(ctx context.Context, pool *pgxpool.Pool, queries [][]float64, topK int) (map[int][]int64, []float64, string, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, nil, "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SET LOCAL enable_indexscan = off"); err != nil {
		return nil, nil, "", err
	}
	if _, err := tx.Exec(ctx, "SET LOCAL enable_indexonlyscan = off"); err != nil {
		return nil, nil, "", err
	}
	plan, err := benchExplainText(ctx, tx, benchExactQuery, application.FormatVector(queries[0]), topK)
	if err != nil {
		return nil, nil, "", err
	}
	result := make(map[int][]int64, len(queries))
	lat := make([]float64, 0, len(queries))
	for i, vec := range queries {
		t0 := time.Now()
		rows, err := tx.Query(ctx, benchExactQuery, application.FormatVector(vec), topK)
		if err != nil {
			return nil, nil, "", err
		}
		ids := make([]int64, 0, topK)
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, nil, "", err
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, nil, "", err
		}
		rows.Close()
		lat = append(lat, benchMsSince(t0))
		result[i] = ids
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, nil, "", err
	}
	return result, lat, plan, nil
}

func benchANNPass(ctx context.Context, q benchQuerier, queries [][]float64, exact map[int][]int64, topK int) ([]float64, float64, error) {
	samples := make([]float64, 0, len(queries))
	hits := 0
	for i, vec := range queries {
		t0 := time.Now()
		rows, err := q.Query(ctx, benchANNQuery, application.FormatVector(vec), topK)
		if err != nil {
			return nil, 0, err
		}
		ids := make([]int64, 0, topK)
		for rows.Next() {
			var id int64
			var score float64
			if err := rows.Scan(&id, &score); err != nil {
				rows.Close()
				return nil, 0, err
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, 0, err
		}
		rows.Close()
		samples = append(samples, benchMsSince(t0))
		hits += benchIntersectionSize(ids, exact[i])
	}
	return samples, float64(hits) / float64(len(queries)*topK), nil
}

func benchANNSection(ctx context.Context, w io.Writer, pool *pgxpool.Pool, opts benchOpts, corpus benchCorpus) error {
	queries, err := sampleBenchQueries(ctx, pool, opts.Queries, corpus)
	if err != nil {
		return err
	}
	if len(queries) < opts.Queries {
		return fmt.Errorf("sampled %d query vectors, want %d", len(queries), opts.Queries)
	}
	exact, exactLat, exactPlan, err := benchExactTopK(ctx, pool, queries, opts.TopK)
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "\n== ANN Top-%d over %d embeddings (%d query vectors, ef_search=default) ==\n", opts.TopK, corpus.embeddings, len(queries))
	fmt.Fprintf(w, "exact brute-force plan (enable_indexscan=off):\n%s\n", indentBenchText(exactPlan))
	if !strings.Contains(exactPlan, "Seq Scan") {
		fmt.Fprintf(w, "WARNING: the exact baseline plan has no seq scan — recall may be measured against an indexed plan\n")
	}
	ep50, ep95 := benchPercentiles(exactLat)
	fmt.Fprintf(w, "exact brute force: p50=%.2f ms, p95=%.2f ms (n=%d)\n", ep50, ep95, len(exactLat))

	var coldSamples, warmSamples []float64
	passRecall := make([]float64, 0, opts.ANNPasses)
	for p := 0; p < opts.ANNPasses; p++ {
		samples, recall, err := benchANNPass(ctx, pool, queries, exact, opts.TopK)
		if err != nil {
			return err
		}
		passRecall = append(passRecall, recall)
		if p == 0 {
			coldSamples = samples
		} else {
			warmSamples = append(warmSamples, samples...)
		}
	}
	cp50, cp95 := benchPercentiles(coldSamples)
	wp50, wp95 := benchPercentiles(warmSamples)
	all := append(append([]float64{}, coldSamples...), warmSamples...)
	ap50, ap95 := benchPercentiles(all)
	fmt.Fprintf(w, "ANN cold  pass 1   (n=%d): p50=%.2f ms, p95=%.2f ms\n", len(coldSamples), cp50, cp95)
	fmt.Fprintf(w, "ANN warm  passes 2+ (n=%d): p50=%.2f ms, p95=%.2f ms\n", len(warmSamples), wp50, wp95)
	fmt.Fprintf(w, "ANN all   passes    (n=%d): p50=%.2f ms, p95=%.2f ms\n", len(all), ap50, ap95)
	fmt.Fprintf(w, "recall@%d: mean=%.4f (per-pass: %s)\n", opts.TopK, benchMean(passRecall), benchFormatRecalls(passRecall))
	if wp50 > 0 {
		fmt.Fprintf(w, "HNSW vs exact (warm p50): %.1fx faster\n", ep50/wp50)
	}
	return nil
}

func benchHNSWSection(ctx context.Context, w io.Writer, pool *pgxpool.Pool, opts benchOpts, corpus benchCorpus) error {
	efs, err := benchParseEFList(opts.EFList)
	if err != nil {
		return err
	}
	queries, err := sampleBenchQueries(ctx, pool, opts.Queries, corpus)
	if err != nil {
		return err
	}
	if len(queries) < opts.Queries {
		return fmt.Errorf("sampled %d query vectors, want %d", len(queries), opts.Queries)
	}
	exact, _, _, err := benchExactTopK(ctx, pool, queries, opts.TopK)
	if err != nil {
		return err
	}
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	// Загружаем pgvector на этом соединении, чтобы GUC hnsw.* стали видны.
	var dims int
	if err := conn.QueryRow(ctx, "SELECT vector_dims('[0,0,0]'::vector)").Scan(&dims); err != nil {
		return err
	}

	fmt.Fprintf(w, "\n== HNSW ef_search sweep (Top-%d, %d query vectors, 1 warmup + 2 measured passes per ef) ==\n", opts.TopK, len(queries))
	fmt.Fprintf(w, "%-12s %-12s %-12s %-12s\n", "ef_search", "p50 ms", "p95 ms", "recall@K")
	for _, ef := range efs {
		if _, err := conn.Exec(ctx, fmt.Sprintf("SET hnsw.ef_search = %d", ef)); err != nil {
			return err
		}
		if _, _, err := benchANNPass(ctx, conn, queries, exact, opts.TopK); err != nil { // warmup, discard
			return err
		}
		var samples []float64
		recalls := make([]float64, 0, 2)
		for p := 0; p < 2; p++ {
			s, r, err := benchANNPass(ctx, conn, queries, exact, opts.TopK)
			if err != nil {
				return err
			}
			samples = append(samples, s...)
			recalls = append(recalls, r)
		}
		p50, p95 := benchPercentiles(samples)
		rc := benchMean(recalls)
		fmt.Fprintf(w, "%-12d %-12.2f %-12.2f %-12.4f\n", ef, p50, p95, rc)
	}
	if _, err := conn.Exec(ctx, "RESET hnsw.ef_search"); err != nil {
		return err
	}
	return benchFilteredReport(ctx, w, pool, conn, queries, opts)
}

// benchFilteredReport показывает поведение фильтрованного ANN: EXPLAIN-планы
// и число результатов для разной селективности фильтра, включая случай <K
// и демонстрацию iterative_scan=off.
func benchFilteredReport(ctx context.Context, w io.Writer, pool *pgxpool.Pool, conn benchQuerier, queries [][]float64, opts benchOpts) error {
	var model string
	if err := pool.QueryRow(ctx, "SELECT embedding_model FROM embeddings LIMIT 1").Scan(&model); err != nil {
		return err
	}
	var publishedID pgtype.UUID
	if err := pool.QueryRow(ctx, "SELECT id FROM dataset_versions WHERE status = 'published' ORDER BY version_number LIMIT 1").Scan(&publishedID); err != nil {
		return err
	}
	var tinyGroup string
	var tinyRows int
	if err := pool.QueryRow(ctx,
		"SELECT group_key, count(*) AS n FROM records WHERE version_id = $1 AND split = 'test' GROUP BY group_key ORDER BY count(*) ASC, group_key ASC LIMIT 1",
		publishedID).Scan(&tinyGroup, &tinyRows); err != nil {
		return err
	}
	q0 := application.FormatVector(queries[0])

	fmt.Fprintf(w, "\n== filtered ANN behaviour (model=%s, published version, split=test) ==\n", model)

	planA, err := benchExplainText(ctx, conn, benchFilteredQuery, q0, model, publishedID, "test", opts.TopK)
	if err != nil {
		return err
	}
	gotA, err := benchCountRows(ctx, conn, benchFilteredQuery, q0, model, publishedID, "test", opts.TopK)
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "\n[A] version+split filter: results=%d (K=%d)\n%s", gotA, opts.TopK, indentBenchText(planA))

	planB, err := benchExplainText(ctx, conn, benchFilteredTinyQuery, q0, model, publishedID, "test", tinyGroup, opts.TopK)
	if err != nil {
		return err
	}
	gotB, err := benchCountRows(ctx, conn, benchFilteredTinyQuery, q0, model, publishedID, "test", tinyGroup, opts.TopK)
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "\n[B] version+split+group_key filter (group %q matches %d rows): results=%d (K=%d) — fewer than K because the filter matches fewer rows than K\n%s",
		tinyGroup, tinyRows, gotB, opts.TopK, indentBenchText(planB))

	planC, err := benchExplainText(ctx, conn, benchFilteredSplitQuery, q0, model, "test", opts.TopK)
	if err != nil {
		return err
	}
	gotC, err := benchCountRows(ctx, conn, benchFilteredSplitQuery, q0, model, "test", opts.TopK)
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "\n[C] split-only filter (no version; composite index unusable): results=%d (K=%d)\n%s", gotC, opts.TopK, indentBenchText(planC))

	if _, err := conn.Exec(ctx, "SET hnsw.ef_search = 10"); err != nil {
		return err
	}
	if _, err := conn.Exec(ctx, "SET hnsw.iterative_scan = off"); err != nil {
		return err
	}
	planD, err := benchExplainText(ctx, conn, benchFilteredQuery, q0, model, publishedID, "test", opts.TopK)
	if err != nil {
		return err
	}
	gotD, err := benchCountRows(ctx, conn, benchFilteredQuery, q0, model, publishedID, "test", opts.TopK)
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "\n[D] version+split filter, ef_search=10, iterative_scan=off: results=%d (K=%d)\n%s", gotD, opts.TopK, indentBenchText(planD))
	if _, err := conn.Exec(ctx, "RESET hnsw.iterative_scan"); err != nil {
		return err
	}
	if _, err := conn.Exec(ctx, "RESET hnsw.ef_search"); err != nil {
		return err
	}
	return nil
}

func benchBulkSection(ctx context.Context, w io.Writer, pool *pgxpool.Pool, opts benchOpts) error {
	var datasetID pgtype.UUID
	if err := pool.QueryRow(ctx, "SELECT id FROM datasets ORDER BY created_at LIMIT 1").Scan(&datasetID); err != nil {
		return fmt.Errorf("no dataset in bench database: %w", err)
	}
	var versionID pgtype.UUID
	err := pool.QueryRow(ctx,
		"SELECT id FROM dataset_versions WHERE dataset_id = $1 AND status = 'draft' ORDER BY version_number LIMIT 1",
		datasetID).Scan(&versionID)
	if errors.Is(err, pgx.ErrNoRows) {
		err = pool.QueryRow(ctx,
			"INSERT INTO dataset_versions (dataset_id, version_key, version_number, status) VALUES ($1, 'bench', 99, 'draft') RETURNING id",
			datasetID).Scan(&versionID)
	}
	if err != nil {
		return err
	}

	fmt.Fprintf(w, "\n== bulk ingest: %d records per package via application.RecordBulkUpsert (%d warmup + %d measured iterations) ==\n",
		opts.BulkSize, opts.BulkWarmup, opts.BulkIters)
	durations := make([]float64, 0, opts.BulkIters)
	warmup := make([]float64, 0, opts.BulkWarmup)
	for it := 0; it < opts.BulkWarmup+opts.BulkIters; it++ {
		recs, err := benchPackage(it, opts.BulkSize)
		if err != nil {
			return err
		}
		t0 := time.Now()
		tx, err := pool.Begin(ctx)
		if err != nil {
			return err
		}
		counts, conflict, err := application.RecordBulkUpsert(ctx, tx, datasetID, versionID, recs)
		if err != nil {
			_ = tx.Rollback(ctx)
			return err
		}
		if conflict != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("iteration %d: unexpected conflicts: %d", it, conflict.Counts.Conflicts)
		}
		if err := tx.Commit(ctx); err != nil {
			_ = tx.Rollback(ctx)
			return err
		}
		d := benchMsSince(t0)
		if it < opts.BulkWarmup {
			warmup = append(warmup, d)
			fmt.Fprintf(w, "  warmup %d/%d: %9.1f ms (inserted=%d, discarded)\n", it+1, opts.BulkWarmup, d, counts.Inserted)
			continue
		}
		durations = append(durations, d)
		fmt.Fprintf(w, "  iter %2d/%d: %9.1f ms (inserted=%d)\n", it-opts.BulkWarmup+1, opts.BulkIters, d, counts.Inserted)
	}
	p50, p95 := benchPercentiles(durations)
	lo, hi := benchMinMax(durations)
	fmt.Fprintf(w, "bulk %d records: p50=%.1f ms (%.2f s), p95=%.1f ms (%.2f s), min=%.1f ms, max=%.1f ms (n=%d)\n",
		opts.BulkSize, p50, p50/1000, p95, p95/1000, lo, hi, len(durations))
	if len(warmup) > 0 {
		w50, w95 := benchPercentiles(warmup)
		fmt.Fprintf(w, "warmup (cold, discarded from percentiles): p50=%.1f ms, p95=%.1f ms\n", w50, w95)
	}
	return nil
}

// benchPackage детерминированно собирает пакет из n записей для бенча
// загрузки. Ключи уникальны на каждую итерацию (чистый insert-путь),
// группы фиксированы (group → split инвариант соблюдён), content_hash
// считается канонической функцией домена.
func benchPackage(iter, n int) ([]domain.RecordInput, error) {
	recs := make([]domain.RecordInput, 0, n)
	for i := 0; i < n; i++ {
		groupKey := fmt.Sprintf("bench-group-%d", i%250)
		split := "train"
		externalKey := fmt.Sprintf("bench-%d-%06d", iter, i)
		payload := json.RawMessage(fmt.Sprintf(
			`{"text":"synthetic bench record %d-%d for ingest benchmarking","language":"en","service":"datahub-bench","model":"bench-model-v1","severity":"info","event_time":"2026-01-01T00:00:00Z","source":"generate_datahub_dataset.py","attributes":{"batch_size":32,"retry_count":0}}`,
			iter, i))
		hash, err := domain.ContentHash(groupKey, split, payload)
		if err != nil {
			return nil, fmt.Errorf("record %s: content hash: %w", externalKey, err)
		}
		recs = append(recs, domain.RecordInput{
			VersionKey:  "bench",
			ExternalKey: externalKey,
			GroupKey:    groupKey,
			Split:       split,
			ContentHash: hash,
			Payload:     payload,
		})
	}
	return recs, nil
}

func benchExplainText(ctx context.Context, q benchQuerier, sql string, args ...any) (string, error) {
	rows, err := q.Query(ctx, "EXPLAIN (COSTS OFF) "+sql, args...)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var sb strings.Builder
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return "", err
		}
		sb.WriteString(line + "\n")
	}
	return sb.String(), rows.Err()
}

func benchCountRows(ctx context.Context, q benchQuerier, sql string, args ...any) (int, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		n++
	}
	return n, rows.Err()
}

func benchParseEFList(s string) ([]int, error) {
	var out []int
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		n, err := strconv.Atoi(part)
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("invalid --ef-search value %q", part)
		}
		out = append(out, n)
	}
	if len(out) == 0 {
		return nil, errors.New("--ef-search must list at least one positive integer")
	}
	return out, nil
}

func benchMsSince(t time.Time) float64 { return float64(time.Since(t).Nanoseconds()) / 1e6 }

func benchIntersectionSize(a, b []int64) int {
	set := make(map[int64]bool, len(a))
	for _, x := range a {
		set[x] = true
	}
	n := 0
	for _, x := range b {
		if set[x] {
			n++
		}
	}
	return n
}

// benchPercentile — процентиль методом nearest-rank по отсортированной
// выборке: ранг = ceil(p/100 * n) (линейная интерполяция не используется).
func benchPercentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	rank := int(math.Ceil(p / 100 * float64(len(sorted))))
	if rank < 1 {
		rank = 1
	}
	if rank > len(sorted) {
		rank = len(sorted)
	}
	return sorted[rank-1]
}

func benchPercentiles(samples []float64) (p50, p95 float64) {
	s := append([]float64(nil), samples...)
	sort.Float64s(s)
	return benchPercentile(s, 50), benchPercentile(s, 95)
}

func benchMean(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	var s float64
	for _, x := range v {
		s += x
	}
	return s / float64(len(v))
}

func benchMinMax(v []float64) (float64, float64) {
	if len(v) == 0 {
		return 0, 0
	}
	lo, hi := v[0], v[0]
	for _, x := range v {
		if x < lo {
			lo = x
		}
		if x > hi {
			hi = x
		}
	}
	return lo, hi
}

func benchFormatRecalls(v []float64) string {
	parts := make([]string, len(v))
	for i, x := range v {
		parts[i] = strconv.FormatFloat(x, 'f', 4, 64)
	}
	return strings.Join(parts, ", ")
}

func indentBenchText(s string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i, l := range lines {
		lines[i] = "    " + l
	}
	return strings.Join(lines, "\n") + "\n"
}
