package integration

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/matvievsky/datahub/internal/application"
)

func TestDatasetStatusAPI(t *testing.T) {
	pool := requireIT(t)
	resetDB(t)
	api := apiServer(t, pool)
	for _, tc := range []struct {
		key, supplied, expected string
	}{
		{"default-status", "", "active"},
		{"archived-dataset", "archived", "archived"},
	} {
		req := map[string]string{"dataset_key": tc.key, "name": tc.key, "task_type": "text"}
		if tc.supplied != "" {
			req["status"] = tc.supplied
		}
		resp, body := doPost(t, api.URL+"/datasets", req)
		var created struct{ ID, Status string }
		if resp.StatusCode != http.StatusCreated || json.Unmarshal(body, &created) != nil || created.ID == "" || created.Status != tc.expected {
			t.Fatalf("create %s: HTTP %d %s", tc.key, resp.StatusCode, body)
		}
		resp, body = doGet(t, api.URL+"/datasets/"+created.ID+"/stats")
		var stats struct {
			DatasetStatus string `json:"dataset_status"`
		}
		if resp.StatusCode != http.StatusOK || json.Unmarshal(body, &stats) != nil || stats.DatasetStatus != tc.expected {
			t.Fatalf("stats %s: HTTP %d %s", tc.key, resp.StatusCode, body)
		}
	}

	resp, body := doPost(t, api.URL+"/datasets", map[string]string{
		"dataset_key": "invalid-status", "name": "invalid", "task_type": "text", "status": "published",
	})
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("version-only status: HTTP %d %s", resp.StatusCode, body)
	}
}

func TestImportPreservesDatasetStatus(t *testing.T) {
	pool := requireIT(t)
	resetDB(t)
	ctx := t.Context()
	dir := t.TempDir()
	for _, name := range []string{"records.jsonl", "annotations.jsonl", "embeddings.jsonl"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	importDataset := func(key, supplied, expected string) {
		t.Helper()
		ds := map[string]string{"dataset_key": key, "name": key, "task_type": "text"}
		if supplied != "" {
			ds["status"] = supplied
		}
		meta, err := json.Marshal(map[string]any{"datasets": []map[string]string{ds}})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "datasets.json"), meta, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := application.ImportDataDir(ctx, pool, dir); err != nil {
			t.Fatal(err)
		}
		var status string
		if err := pool.QueryRow(ctx, "SELECT status FROM datasets WHERE dataset_key=$1", key).Scan(&status); err != nil {
			t.Fatal(err)
		}
		if status != expected {
			t.Fatalf("import %q, input status %q: got %q, want %q", key, supplied, status, expected)
		}
	}
	importDataset("legacy", "", "active")
	if _, err := pool.Exec(ctx, "UPDATE datasets SET status='archived' WHERE dataset_key='legacy'"); err != nil {
		t.Fatal(err)
	}
	importDataset("legacy", "", "archived")
	importDataset("initially-archived", "archived", "archived")
	importDataset("initially-archived", "active", "archived")
}
