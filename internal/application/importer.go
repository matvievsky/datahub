package application

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/matvievsky/datahub/internal/domain"
)

// InvalidRow — a rejected input JSONL line (CLI importer report).
type InvalidRow struct {
	File   string `json:"file"`
	Line   int    `json:"line"`
	Kind   string `json:"kind"`
	Reason string `json:"reason"`
}

// VersionImportResult — version state after import.
type VersionImportResult struct {
	VersionKey      string `json:"version_key"`
	Status          string `json:"status"`
	RecordCount     int64  `json:"record_count"`
	VersionChecksum string `json:"version_checksum,omitempty"`
}

// ImportReport — result of importing a data directory.
type ImportReport struct {
	DatasetKey  string                `json:"dataset_key"`
	Versions    []VersionImportResult `json:"versions"`
	Records     UpsertCounts          `json:"records"`
	Annotations UpsertCounts          `json:"annotations"`
	Embeddings  UpsertCounts          `json:"embeddings"`
	Invalid     []InvalidRow          `json:"invalid_rows"`
}

// PackageResult — result of applying a replay package to one version.
type PackageResult struct {
	VersionKey string          `json:"version_key"`
	Counts     UpsertCounts    `json:"counts"`
	Conflict   *ConflictResult `json:"-"`
}

const (
	recordFlushChunk     = 5000
	annotationFlushChunk = 1000
	embeddingFlushChunk  = 200
	scanMaxLine          = 8 << 20
)

// datasetSpec — dataset description from datasets.json.
type datasetSpec struct {
	DatasetKey  string `json:"dataset_key"`
	Name        string `json:"name"`
	Description string `json:"description"`
	TaskType    string `json:"task_type"`
}

// versionSpec — version description from datasets.json.
type versionSpec struct {
	VersionKey         string `json:"version_key"`
	DatasetKey         string `json:"dataset_key"`
	VersionNumber      int    `json:"version_number"`
	DesiredFinalStatus string `json:"desired_final_status"`
	Author             string `json:"author"`
}

type datasetsFile struct {
	Datasets []datasetSpec `json:"datasets"`
	Versions []versionSpec `json:"versions"`
}

// recordKey — record key in the mapping (version_key, external_key) → record_id.
type recordKey struct {
	VersionKey  string
	ExternalKey string
}

// ImportDataDir imports a data directory (datasets.json + records/annotations/
// embeddings JSONL) into the DB. Idempotent: re-running does not grow row
// counts (existing keys are classified as skipped).
//
// Order (spec §6): datasets + versions as draft → records → groups mapping →
// publishing versions with desired_final_status="published" (v1); the rest
// stay draft (v2). Files are processed streaming (per line/chunk); the
// whole file is never loaded into memory.
func ImportDataDir(ctx context.Context, pool *pgxpool.Pool, dataDir string) (*ImportReport, error) {
	raw, err := os.ReadFile(filepath.Join(dataDir, "datasets.json"))
	if err != nil {
		return nil, fmt.Errorf("import: read datasets.json: %w", err)
	}
	var spec datasetsFile
	if err := json.Unmarshal(raw, &spec); err != nil {
		return nil, fmt.Errorf("import: parse datasets.json: %w", err)
	}
	if len(spec.Datasets) != 1 {
		return nil, fmt.Errorf("import: expected exactly 1 dataset in datasets.json, got %d", len(spec.Datasets))
	}
	ds := spec.Datasets[0]
	datasetID, versionIDs, err := ensureDatasetAndVersions(ctx, pool, ds, spec.Versions)
	if err != nil {
		return nil, err
	}
	knownGroups, err := loadKnownGroups(ctx, pool, datasetID)
	if err != nil {
		return nil, err
	}
	report := &ImportReport{DatasetKey: ds.DatasetKey}

	if err := importRecords(ctx, pool, datasetID, versionIDs, dataDir, knownGroups, &report.Invalid, &report.Records); err != nil {
		return nil, err
	}
	mapping, err := loadRecordMapping(ctx, pool, datasetID)
	if err != nil {
		return nil, err
	}
	if err := importAnnotations(ctx, pool, mapping, dataDir, &report.Invalid, &report.Annotations); err != nil {
		return nil, err
	}
	if err := importEmbeddings(ctx, pool, mapping, dataDir, &report.Invalid, &report.Embeddings); err != nil {
		return nil, err
	}
	for _, v := range spec.Versions {
		vid, ok := versionIDs[v.VersionKey]
		if !ok {
			continue
		}
		if v.DesiredFinalStatus == "published" {
			st, err := PublishVersion(ctx, pool, vid)
			if err != nil {
				return nil, fmt.Errorf("import: publish %s: %w", v.VersionKey, err)
			}
			report.Versions = append(report.Versions, VersionImportResult{
				VersionKey: v.VersionKey, Status: st.Status,
				RecordCount: st.RecordCount, VersionChecksum: st.VersionChecksum,
			})
			continue
		}
		var cnt int64
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM records WHERE version_id = $1`, vid).Scan(&cnt); err != nil {
			return nil, fmt.Errorf("import: count %s: %w", v.VersionKey, err)
		}
		report.Versions = append(report.Versions, VersionImportResult{
			VersionKey: v.VersionKey, Status: "draft", RecordCount: cnt,
		})
	}
	return report, nil
}

// ensureDatasetAndVersions idempotently creates the dataset and versions
// (status='draft'); existing rows are untouched (ON CONFLICT DO NOTHING).
func ensureDatasetAndVersions(ctx context.Context, pool *pgxpool.Pool, ds datasetSpec, versions []versionSpec) (pgtype.UUID, map[string]pgtype.UUID, error) {
	var datasetID pgtype.UUID
	err := pool.QueryRow(ctx,
		`INSERT INTO datasets (dataset_key, name, description, task_type) VALUES ($1,$2,$3,$4)
		 ON CONFLICT (dataset_key) DO NOTHING RETURNING id`,
		ds.DatasetKey, ds.Name, ds.Description, ds.TaskType).Scan(&datasetID)
	if err == pgx.ErrNoRows {
		err = pool.QueryRow(ctx, `SELECT id FROM datasets WHERE dataset_key = $1`, ds.DatasetKey).Scan(&datasetID)
	}
	if err != nil {
		return pgtype.UUID{}, nil, fmt.Errorf("import: dataset %s: %w", ds.DatasetKey, err)
	}
	versionIDs := make(map[string]pgtype.UUID, len(versions))
	for _, v := range versions {
		var vid pgtype.UUID
		err := pool.QueryRow(ctx,
			`INSERT INTO dataset_versions (dataset_id, version_key, version_number, status, author)
			 VALUES ($1,$2,$3,'draft',$4)
			 ON CONFLICT (dataset_id, version_key) DO NOTHING RETURNING id`,
			datasetID, v.VersionKey, v.VersionNumber, v.Author).Scan(&vid)
		if err == pgx.ErrNoRows {
			err = pool.QueryRow(ctx,
				`SELECT id FROM dataset_versions WHERE dataset_id = $1 AND version_key = $2`, datasetID, v.VersionKey).Scan(&vid)
		}
		if err != nil {
			return pgtype.UUID{}, nil, fmt.Errorf("import: version %s: %w", v.VersionKey, err)
		}
		versionIDs[v.VersionKey] = vid
	}
	return datasetID, versionIDs, nil
}

// loadKnownGroups — canonical group_key → split mapping from the groups table.
func loadKnownGroups(ctx context.Context, pool *pgxpool.Pool, datasetID pgtype.UUID) (map[string]string, error) {
	rows, err := pool.Query(ctx, `SELECT group_key, split FROM groups WHERE dataset_id = $1`, datasetID)
	if err != nil {
		return nil, fmt.Errorf("import: load groups: %w", err)
	}
	out := make(map[string]string)
	if err := func() error {
		defer rows.Close()
		for rows.Next() {
			var gk, sp string
			if err := rows.Scan(&gk, &sp); err != nil {
				return err
			}
			out[gk] = sp
		}
		return rows.Err()
	}(); err != nil {
		return nil, fmt.Errorf("import: load groups: %w", err)
	}
	return out, nil
}

// importRecords streams records.jsonl, validates rows (§5 of the spec),
// classifies via RecordBulkUpsert and inserts per version in chunks.
// A conflict in a package → 409 error (the chunk rolls back entirely).
func importRecords(ctx context.Context, pool *pgxpool.Pool, datasetID pgtype.UUID, versionIDs map[string]pgtype.UUID,
	dataDir string, knownGroups map[string]string, invalid *[]InvalidRow, totals *UpsertCounts) error {
	f, err := os.Open(filepath.Join(dataDir, "records.jsonl"))
	if err != nil {
		return fmt.Errorf("import: open records.jsonl: %w", err)
	}
	defer f.Close()
	buffers := make(map[string][]domain.RecordInput)
	flush := func(vk string) error {
		buf := buffers[vk]
		if len(buf) == 0 {
			return nil
		}
		tx, err := pool.Begin(ctx)
		if err != nil {
			return fmt.Errorf("import: records %s: begin: %w", vk, err)
		}
		counts, conflict, err := RecordBulkUpsert(ctx, tx, datasetID, versionIDs[vk], buf)
		if err != nil {
			tx.Rollback(ctx)
			return fmt.Errorf("import: records %s: %w", vk, err)
		}
		if conflict != nil {
			tx.Rollback(ctx) // full package rollback: no partial inserts
			details := make([]domain.ConflictDetail, 0, len(conflict.Details))
			for _, d := range conflict.Details {
				details = append(details, domain.ConflictDetail{
					ExternalKey: d.ExternalKey, ExpectedHash: d.PackageHash, ActualHash: d.StoredHash,
				})
			}
			return domain.ConflictError(details)
		}
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("import: records %s: commit: %w", vk, err)
		}
		totals.Inserted += counts.Inserted
		totals.Skipped += counts.Skipped
		totals.Conflicts += counts.Conflicts
		buffers[vk] = nil
		return nil
	}
	line := 0
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), scanMaxLine)
	for sc.Scan() {
		line++
		text := strings.TrimSpace(sc.Text())
		if text == "" {
			continue
		}
		var r domain.RecordInput
		if err := json.Unmarshal([]byte(text), &r); err != nil {
			*invalid = append(*invalid, InvalidRow{File: "records.jsonl", Line: line, Kind: "parse", Reason: err.Error()})
			continue
		}
		if _, ok := versionIDs[r.VersionKey]; !ok {
			*invalid = append(*invalid, InvalidRow{File: "records.jsonl", Line: line, Kind: "unknown_version", Reason: r.VersionKey})
			continue
		}
		if err := domain.ValidateRecord(r, knownGroups); err != nil {
			*invalid = append(*invalid, InvalidRow{File: "records.jsonl", Line: line, Kind: "invalid", Reason: err.Error()})
			continue
		}
		if _, ok := knownGroups[r.GroupKey]; !ok {
			knownGroups[r.GroupKey] = r.Split
		}
		buffers[r.VersionKey] = append(buffers[r.VersionKey], r)
		if len(buffers[r.VersionKey]) >= recordFlushChunk {
			if err := flush(r.VersionKey); err != nil {
				return err
			}
		}
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("import: scan records.jsonl: %w", err)
	}
	for vk := range buffers {
		if err := flush(vk); err != nil {
			return err
		}
	}
	return nil
}

// loadRecordMapping — (version_key, external_key) → record_id mapping for
// all dataset records (needed for annotation and embedding references).
func loadRecordMapping(ctx context.Context, pool *pgxpool.Pool, datasetID pgtype.UUID) (map[recordKey]int64, error) {
	rows, err := pool.Query(ctx,
		`SELECT v.version_key, r.external_key, r.id FROM records r
		 JOIN dataset_versions v ON v.id = r.version_id WHERE v.dataset_id = $1`, datasetID)
	if err != nil {
		return nil, fmt.Errorf("import: record mapping: %w", err)
	}
	out := make(map[recordKey]int64)
	if err := func() error {
		defer rows.Close()
		for rows.Next() {
			var vk, ek string
			var id int64
			if err := rows.Scan(&vk, &ek, &id); err != nil {
				return err
			}
			out[recordKey{vk, ek}] = id
		}
		return rows.Err()
	}(); err != nil {
		return nil, fmt.Errorf("import: record mapping: %w", err)
	}
	return out, nil
}

// importAnnotations streams annotations.jsonl, validates, resolves the
// record reference and inserts in chunks (idempotent by annotation_key).
func importAnnotations(ctx context.Context, pool *pgxpool.Pool, mapping map[recordKey]int64,
	dataDir string, invalid *[]InvalidRow, totals *UpsertCounts) error {
	f, err := os.Open(filepath.Join(dataDir, "annotations.jsonl"))
	if err != nil {
		return fmt.Errorf("import: open annotations.jsonl: %w", err)
	}
	defer f.Close()
	buf := make([]AnnotationRow, 0, annotationFlushChunk)
	flush := func() error {
		if len(buf) == 0 {
			return nil
		}
		tx, err := pool.Begin(ctx)
		if err != nil {
			return fmt.Errorf("import: annotations: begin: %w", err)
		}
		counts, err := AnnotationBulkInsert(ctx, tx, buf)
		if err != nil {
			tx.Rollback(ctx)
			return fmt.Errorf("import: annotations: %w", err)
		}
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("import: annotations: commit: %w", err)
		}
		totals.Inserted += counts.Inserted
		totals.Skipped += counts.Skipped
		buf = buf[:0]
		return nil
	}
	line := 0
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), scanMaxLine)
	for sc.Scan() {
		line++
		text := strings.TrimSpace(sc.Text())
		if text == "" {
			continue
		}
		var a domain.AnnotationInput
		if err := json.Unmarshal([]byte(text), &a); err != nil {
			*invalid = append(*invalid, InvalidRow{File: "annotations.jsonl", Line: line, Kind: "parse", Reason: err.Error()})
			continue
		}
		if err := domain.ValidateAnnotation(a); err != nil {
			*invalid = append(*invalid, InvalidRow{File: "annotations.jsonl", Line: line, Kind: "invalid", Reason: err.Error()})
			continue
		}
		id, ok := mapping[recordKey{a.VersionKey, a.ExternalKey}]
		if !ok {
			*invalid = append(*invalid, InvalidRow{File: "annotations.jsonl", Line: line, Kind: "record_not_found",
				Reason: fmt.Sprintf("%s/%s", a.VersionKey, a.ExternalKey)})
			continue
		}
		var conf *string
		if len(a.Confidence) > 0 {
			s := a.Confidence.String()
			conf = &s
		}
		buf = append(buf, AnnotationRow{
			RecordID: id, AnnotationKey: a.AnnotationKey, AnnotationType: a.AnnotationType,
			Value: a.Value, Annotator: a.Annotator, Confidence: conf,
		})
		if len(buf) >= annotationFlushChunk {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("import: scan annotations.jsonl: %w", err)
	}
	return flush()
}

// importEmbeddings streams embeddings.jsonl, validates (§5 of the spec:
// 384 dimensions, finite numbers, non-zero vector), resolves the record
// reference and inserts in chunks (idempotent by record_id+model pair).
func importEmbeddings(ctx context.Context, pool *pgxpool.Pool, mapping map[recordKey]int64,
	dataDir string, invalid *[]InvalidRow, totals *UpsertCounts) error {
	f, err := os.Open(filepath.Join(dataDir, "embeddings.jsonl"))
	if err != nil {
		return fmt.Errorf("import: open embeddings.jsonl: %w", err)
	}
	defer f.Close()
	buf := make([]EmbeddingRow, 0, embeddingFlushChunk)
	flush := func() error {
		if len(buf) == 0 {
			return nil
		}
		tx, err := pool.Begin(ctx)
		if err != nil {
			return fmt.Errorf("import: embeddings: begin: %w", err)
		}
		counts, err := EmbeddingBulkInsert(ctx, tx, buf)
		if err != nil {
			tx.Rollback(ctx)
			return fmt.Errorf("import: embeddings: %w", err)
		}
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("import: embeddings: commit: %w", err)
		}
		totals.Inserted += counts.Inserted
		totals.Skipped += counts.Skipped
		buf = buf[:0]
		return nil
	}
	line := 0
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), scanMaxLine)
	for sc.Scan() {
		line++
		text := strings.TrimSpace(sc.Text())
		if text == "" {
			continue
		}
		var e domain.EmbeddingInput
		if err := json.Unmarshal([]byte(text), &e); err != nil {
			*invalid = append(*invalid, InvalidRow{File: "embeddings.jsonl", Line: line, Kind: "parse", Reason: err.Error()})
			continue
		}
		if err := domain.ValidateEmbedding(e); err != nil {
			*invalid = append(*invalid, InvalidRow{File: "embeddings.jsonl", Line: line, Kind: "invalid", Reason: err.Error()})
			continue
		}
		id, ok := mapping[recordKey{e.VersionKey, e.ExternalKey}]
		if !ok {
			*invalid = append(*invalid, InvalidRow{File: "embeddings.jsonl", Line: line, Kind: "record_not_found",
				Reason: fmt.Sprintf("%s/%s", e.VersionKey, e.ExternalKey)})
			continue
		}
		buf = append(buf, EmbeddingRow{RecordID: id, Model: e.EmbeddingModel, VectorText: formatVector(e.Vector)})
		if len(buf) >= embeddingFlushChunk {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("import: scan embeddings.jsonl: %w", err)
	}
	return flush()
}

// formatVector — text vector literal for the ::vector cast
// (PostgreSQL vector_in accepts plain decimal format).
func formatVector(v []float64) string {
	parts := make([]string, len(v))
	for i, x := range v {
		parts[i] = strconv.FormatFloat(x, 'f', -1, 64)
	}
	return "[" + strings.Join(parts, ",") + "]"
}

// ReplayFile applies a JSONL records package (each row carries version_key)
// to versions. Each version is one package in one transaction: any
// conflict → 409 + full package rollback (no partial inserts).
// Invalid rows → error before applying.
func ReplayFile(ctx context.Context, pool *pgxpool.Pool, path string) ([]PackageResult, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("replay: open: %w", err)
	}
	defer f.Close()
	type versionPkg struct {
		rows []domain.RecordInput
	}
	pkgs := make(map[string]*versionPkg)
	var order []string
	line := 0
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), scanMaxLine)
	for sc.Scan() {
		line++
		text := strings.TrimSpace(sc.Text())
		if text == "" {
			continue
		}
		var r domain.RecordInput
		if err := json.Unmarshal([]byte(text), &r); err != nil {
			return nil, fmt.Errorf("replay: %s:%d: parse: %w", path, line, err)
		}
		p := pkgs[r.VersionKey]
		if p == nil {
			p = &versionPkg{}
			pkgs[r.VersionKey] = p
			order = append(order, r.VersionKey)
		}
		p.rows = append(p.rows, r)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("replay: scan: %w", err)
	}

	var results []PackageResult
	for _, vk := range order {
		p := pkgs[vk]
		rows, err := pool.Query(ctx,
			`SELECT id, dataset_id FROM dataset_versions WHERE version_key = $1`, vk)
		if err != nil {
			return nil, fmt.Errorf("replay: resolve version: %w", err)
		}
		type verMatch struct {
			id        pgtype.UUID
			datasetID pgtype.UUID
		}
		var matches []verMatch
		if err := func() error {
			defer rows.Close()
			for rows.Next() {
				var m verMatch
				if err := rows.Scan(&m.id, &m.datasetID); err != nil {
					return err
				}
				matches = append(matches, m)
			}
			return rows.Err()
		}(); err != nil {
			return nil, fmt.Errorf("replay: resolve version: %w", err)
		}
		if len(matches) == 0 {
			return nil, fmt.Errorf("replay: version %q not found", vk)
		}
		if len(matches) > 1 {
			return nil, fmt.Errorf("replay: version_key %q is ambiguous across datasets", vk)
		}
		datasetID, versionID := matches[0].datasetID, matches[0].id

		knownGroups, err := loadKnownGroups(ctx, pool, datasetID)
		if err != nil {
			return nil, err
		}
		for _, r := range p.rows {
			if err := domain.ValidateRecord(r, knownGroups); err != nil {
				return nil, fmt.Errorf("replay: version %s: record %s: %w", vk, r.ExternalKey, err)
			}
			if _, ok := knownGroups[r.GroupKey]; !ok {
				knownGroups[r.GroupKey] = r.Split
			}
		}
		tx, err := pool.Begin(ctx)
		if err != nil {
			return nil, fmt.Errorf("replay: begin: %w", err)
		}
		counts, conflict, err := RecordBulkUpsert(ctx, tx, datasetID, versionID, p.rows)
		if err != nil {
			tx.Rollback(ctx)
			return nil, fmt.Errorf("replay: version %s: %w", vk, err)
		}
		if conflict != nil {
			tx.Rollback(ctx) // 409: package rejected entirely, no partial inserts
			results = append(results, PackageResult{VersionKey: vk, Counts: conflict.Counts, Conflict: conflict})
			continue
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, fmt.Errorf("replay: commit: %w", err)
		}
		results = append(results, PackageResult{VersionKey: vk, Counts: counts})
	}
	return results, nil
}
