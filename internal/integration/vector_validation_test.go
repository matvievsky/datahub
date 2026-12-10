package integration

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/matvievsky/datahub/internal/application"
	"github.com/matvievsky/datahub/internal/domain"
)

func vectorJSON(first, second string) json.RawMessage {
	return json.RawMessage("[" + first + "," + second + strings.Repeat(",0", domain.EmbeddingDimension-2) + "]")
}

func TestVectorValidationHTTP(t *testing.T) {
	pool := requireIT(t)
	resetDB(t)
	ds := newDataset(t, "vector-http")
	version := newVersion(t, ds, "v1", 1)
	records := []domain.RecordInput{
		makeRecord(t, "v1", "a", "a", "train", "a"),
		makeRecord(t, "v1", "b", "b", "train", "b"),
	}
	if _, err := bulkUpsert(t, pool, ds, version, records); err != nil {
		t.Fatal(err)
	}
	server := apiServer(t, pool)
	bulkURL := server.URL + "/versions/" + uuidString(version) + "/embeddings:bulk"
	entry := func(key string, vec json.RawMessage) map[string]any {
		return map[string]any{"external_key": key, "embedding_model": "m", "vector": vec}
	}
	search := func(vec json.RawMessage) (*http.Response, []byte) {
		return doPost(t, server.URL+"/search/similar", map[string]any{"version_id": uuidString(version), "embedding_model": "m", "query_vector": vec})
	}
	valid := vectorJSON("0.125", "-0.25")
	for name, bad := range map[string]json.RawMessage{
		"null after nonzero":                       vectorJSON("1", "null"),
		"float32 overflow":                         vectorJSON("1", "1e100"),
		"all coordinates round to zero":            vectorJSON("1e-100", "0"),
		"finite vector with zero squared norm":     vectorJSON("1e-45", "0"),
		"finite vector with infinite squared norm": vectorJSON("1e20", "0"),
	} {
		t.Run(name, func(t *testing.T) {
			resp, body := doPost(t, bulkURL, map[string]any{"embeddings": []any{entry("a", valid), entry("b", bad)}})
			if resp.StatusCode != http.StatusUnprocessableEntity {
				t.Fatalf("bulk: %d %s", resp.StatusCode, body)
			}
			if n := countRows(t, pool, "SELECT count(*) FROM embeddings"); n != 0 {
				t.Fatalf("partial bulk: %d rows", n)
			}
			resp, body = search(bad)
			if resp.StatusCode != http.StatusUnprocessableEntity {
				t.Fatalf("search: %d %s", resp.StatusCode, body)
			}
		})
	}
	resp, body := doPost(t, bulkURL, map[string]any{"embeddings": []any{entry("a", valid)}})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("valid vector: %d %s", resp.StatusCode, body)
	}
	var first, second float32
	if err := pool.QueryRow(t.Context(), "SELECT (embedding::real[])[1], (embedding::real[])[2] FROM embeddings").Scan(&first, &second); err != nil || first != 0.125 || second != -0.25 {
		t.Fatalf("stored coordinates: %v, %v, %v", first, second, err)
	}
	// Historical imports could store vectors whose cosine distance is NaN.
	if _, err := pool.Exec(t.Context(), `INSERT INTO embeddings (record_id,embedding_model,embedding) VALUES ($1,'m',$2::text::vector)`, recordID(t, pool, version, "b"), string(vectorJSON("1e-45", "0"))); err != nil {
		t.Fatal(err)
	}
	resp, body = search(valid)
	var result struct {
		Items []struct {
			Key   string  `json:"external_key"`
			Score float64 `json:"score"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &result); resp.StatusCode != 200 || err != nil || len(result.Items) != 1 || result.Items[0].Key != "a" || result.Items[0].Score != 1 {
		t.Fatalf("valid search: %d %s (%v)", resp.StatusCode, body, err)
	}
}

func TestVectorValidationImport(t *testing.T) {
	pool := requireIT(t)
	resetDB(t)
	dir := t.TempDir()
	data := map[string]string{
		"datasets.json":     `{"datasets":[{"dataset_key":"vector-import","name":"Vector import"}],"versions":[{"version_key":"v1","version_number":1}]}`,
		"annotations.jsonl": "",
	}
	rec, err := json.Marshal(makeRecord(t, "v1", "r", "g", "train", "text"))
	if err != nil {
		t.Fatal(err)
	}
	data["records.jsonl"] = string(rec)
	for i, vec := range []json.RawMessage{vectorJSON("1", "null"), vectorJSON("1e20", "0"), vectorJSON("1", "1e-100")} {
		data["embeddings.jsonl"] += fmt.Sprintf("{\"version_key\":\"v1\",\"external_key\":\"r\",\"embedding_model\":\"m%d\",\"vector\":%s}\n", i, vec)
	}
	for name, content := range data {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	report, err := application.ImportDataDir(t.Context(), pool, dir)
	if err != nil {
		t.Fatal(err)
	}
	if report.Embeddings.Inserted != 1 || len(report.Invalid) != 2 ||
		report.Invalid[0].Kind != "invalid" || report.Invalid[0].Line != 1 ||
		report.Invalid[1].Kind != "invalid" || report.Invalid[1].Line != 2 {
		t.Fatalf("unexpected import counts: embeddings=%+v invalid=%+v", report.Embeddings, report.Invalid)
	}
}
