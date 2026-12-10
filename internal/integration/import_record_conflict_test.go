package integration

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/matvievsky/datahub/internal/application"
	"github.com/matvievsky/datahub/internal/domain"
)

func TestImportSplitConflictRollsBackChunk(t *testing.T) {
	pool := requireIT(t)
	seed := makeRecord(t, "v1", "stored", "shared", "train", "stored")
	changed := makeRecord(t, "v1", "stored", "shared", "val", "stored")
	newRow := makeRecord(t, "v1", "other", "other-group", "test", "new")
	first := makeRecord(t, "v1", "repeated", "shared", "train", "repeat")
	second := makeRecord(t, "v1", "repeated", "shared", "val", "repeat")

	importRows := func(t *testing.T, rows ...domain.RecordInput) (*application.ImportReport, error) {
		t.Helper()
		dir := t.TempDir()
		var records strings.Builder
		enc := json.NewEncoder(&records)
		for _, row := range rows {
			if err := enc.Encode(row); err != nil {
				t.Fatal(err)
			}
		}
		for name, content := range map[string]string{
			"datasets.json":     `{"datasets":[{"dataset_key":"import-chunk","name":"Chunk"}],"versions":[{"version_key":"v1","version_number":1}]}`,
			"records.jsonl":     records.String(),
			"annotations.jsonl": "",
			"embeddings.jsonl":  "",
		} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
				t.Fatal(err)
			}
		}
		return application.ImportDataDir(t.Context(), pool, dir)
	}

	for _, tc := range []struct {
		name                  string
		rows                  []domain.RecordInput
		original, conflicting domain.RecordInput
	}{
		{"stored key", []domain.RecordInput{newRow, changed}, seed, changed},
		{"same chunk", []domain.RecordInput{first, newRow, second}, first, second},
		{"mismatch first", []domain.RecordInput{second, newRow, first}, second, first},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetDB(t)
			ds := newDataset(t, "import-chunk")
			version := newVersion(t, ds, "v1", 1)
			if _, err := bulkUpsert(t, pool, ds, version, []domain.RecordInput{seed}); err != nil {
				t.Fatal(err)
			}
			_, err := importRows(t, tc.rows...)
			var conflict *application.BulkConflictError
			want := application.ConflictEntry{ExternalKey: tc.original.ExternalKey, StoredHash: tc.original.ContentHash, PackageHash: tc.conflicting.ContentHash}
			if !errors.As(err, &conflict) || len(conflict.Details) != 1 || conflict.Details[0] != want {
				t.Errorf("conflicting import returned %v, want %+v", err, want)
			}
			if got := countRows(t, pool, "SELECT count(*) FROM records WHERE version_id=$1", version); got != 1 {
				t.Errorf("version has %d records after conflict, want only the original", got)
			}
			if got := countRows(t, pool, "SELECT count(*) FROM records WHERE version_id=$1 AND external_key=$2 AND content_hash=$3", version, seed.ExternalKey, seed.ContentHash); got != 1 {
				t.Error("stored record changed")
			}
			if got := countRows(t, pool, "SELECT count(*) FROM groups WHERE dataset_id=$1 AND group_key=$2", ds, newRow.GroupKey); got != 0 {
				t.Error("new group survived conflicting import")
			}
		})
	}

	t.Run("invalid group on a distinct key", func(t *testing.T) {
		resetDB(t)
		report, err := importRows(t, seed, second, newRow, seed)
		if err != nil {
			t.Fatal(err)
		}
		if report.Records != (application.UpsertCounts{Inserted: 2, Skipped: 1}) || len(report.Invalid) != 1 ||
			report.Invalid[0].File != "records.jsonl" || report.Invalid[0].Line != 2 || report.Invalid[0].Kind != "invalid" {
			t.Fatalf("unexpected import counts: records=%+v invalid=%+v", report.Records, report.Invalid)
		}
		if got := countRows(t, pool, "SELECT count(*) FROM records WHERE external_key=$1", second.ExternalKey); got != 0 {
			t.Error("record with inconsistent group split was inserted")
		}
	})
}
