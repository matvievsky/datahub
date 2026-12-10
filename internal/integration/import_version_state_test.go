package integration

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/matvievsky/datahub/internal/application"
)

func TestReimportReportsCurrentVersionState(t *testing.T) {
	pool := requireIT(t)
	resetDB(t)
	ctx := t.Context()
	version := newVersion(t, newDataset(t, "report"), "v1", 1)
	dir := t.TempDir()
	record, err := json.Marshal(makeRecord(t, "v1", "r", "g", "train", "example"))
	if err != nil {
		t.Fatal(err)
	}
	for file, data := range map[string]string{
		"datasets.json":     `{"datasets":[{"dataset_key":"report","name":"Report"}],"versions":[{"version_key":"v1","version_number":1,"desired_final_status":"draft"}]}`,
		"records.jsonl":     string(record),
		"annotations.jsonl": "",
		"embeddings.jsonl":  "",
	} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	checkReport := func(status, checksum string, inserted int) {
		t.Helper()
		report, err := application.ImportDataDir(ctx, pool, dir)
		if err != nil {
			t.Fatal(err)
		}
		want := application.VersionImportResult{VersionKey: "v1", Status: status, RecordCount: 1, VersionChecksum: checksum}
		if len(report.Versions) != 1 || report.Versions[0] != want {
			t.Errorf("reported versions = %+v, want %+v", report.Versions, want)
		}
		if report.Records != (application.UpsertCounts{Inserted: inserted, Skipped: 1 - inserted}) {
			t.Errorf("report for %s: unexpected record counts %+v", status, report.Records)
		}
	}
	checkReport("draft", "", 1)
	published, err := application.PublishVersion(ctx, pool, version)
	if err != nil {
		t.Fatal(err)
	}
	checkReport("published", published.VersionChecksum, 0)
	if _, err := pool.Exec(ctx, "UPDATE dataset_versions SET status='archived' WHERE id=$1", version); err != nil {
		t.Fatal(err)
	}
	checkReport("archived", published.VersionChecksum, 0)
}
