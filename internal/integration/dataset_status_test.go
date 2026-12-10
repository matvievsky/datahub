package integration

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/matvievsky/datahub/internal/application"
	"github.com/matvievsky/datahub/internal/domain"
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

func TestDatasetStatsContract(t *testing.T) {
	pool := requireIT(t)
	resetDB(t)
	api := apiServer(t, pool)
	dataset := newDataset(t, "stats")
	id := uuidString(dataset)
	check := func(id string, status int, wantJSON string) {
		t.Helper()
		resp, body := doGet(t, api.URL+"/datasets/"+id+"/stats")
		if resp.StatusCode != status {
			t.Fatalf("stats for %q: HTTP %d, want %d: %s", id, resp.StatusCode, status, body)
		}
		var got, want any
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(wantJSON), &want); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("stats for %q: got %s, want %s", id, body, wantJSON)
		}
	}
	check("invalid", http.StatusBadRequest, `{"error":{"code":400,"message":"invalid identifier format"}}`)
	check("00000000-0000-0000-0000-000000000000", http.StatusNotFound, `{"error":{"code":404,"message":"dataset not found"}}`)
	check(id, http.StatusOK, fmt.Sprintf(`{"dataset_id":%q,"dataset_status":"active","versions":[]}`, id))

	newVersion(t, newDataset(t, "other-stats"), "other", 1)
	newVersion(t, dataset, "empty", 2)
	version := newVersion(t, dataset, "populated", 1)
	records := []domain.RecordInput{
		makeRecord(t, "populated", "r1", "g1", "train", "first"),
		makeRecord(t, "populated", "r2", "g2", "train", "second"),
		makeRecord(t, "populated", "r3", "g3", "val", "third"),
		makeRecord(t, "populated", "r4", "g4", "test", "fourth"),
	}
	if _, err := bulkUpsert(t, pool, dataset, version, records); err != nil {
		t.Fatal(err)
	}
	_, err := pool.Exec(t.Context(), `
		INSERT INTO annotations (record_id, annotation_key, annotation_type, value)
		VALUES ($1, 'a1', 'label', '1'), ($1, 'a2', 'label', '2')`, recordID(t, pool, version, "r1"))
	if err != nil {
		t.Fatal(err)
	}
	check(id, http.StatusOK, fmt.Sprintf(`{"dataset_id":%q,"dataset_status":"active","versions":[
		{"version_key":"populated","records_by_split":{"train":2,"val":1,"test":1},"annotated_records":1,"annotation_coverage":0.25},
		{"version_key":"empty","records_by_split":{"train":0,"val":0,"test":0},"annotated_records":0,"annotation_coverage":0}
	]}`, id))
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
