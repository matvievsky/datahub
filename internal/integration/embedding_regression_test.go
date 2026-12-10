package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	httpadapter "github.com/matvievsky/datahub/internal/adapter/http"
	"github.com/matvievsky/datahub/internal/application"
	"github.com/matvievsky/datahub/internal/config"
	"github.com/matvievsky/datahub/internal/domain"
)

func TestLegacyEmbeddingPublishAndSearch(t *testing.T) {
	pool := requireIT(t)
	resetDB(t)
	ds := newDataset(t, "legacy-embeddings")
	server := apiServer(t, pool)
	ctx := t.Context()

	for i, vector := range []struct {
		name string
		vec  json.RawMessage
	}{
		{"underflow", vectorJSON("1e-45", "0")},
		{"overflow", vectorJSON("1e20", "0")},
		{"sum overflows", vectorJSON("1.4e19", "1.4e19")},
		{"zero", vectorJSON("0", "0")},
	} {
		t.Run(vector.name, func(t *testing.T) {
			versionKey := fmt.Sprintf("v%d", i+1)
			v := newVersion(t, ds, versionKey, i+1)
			records := []domain.RecordInput{
				makeRecord(t, versionKey, "legacy", "grp", "train", "legacy"),
				makeRecord(t, versionKey, "valid", "grp", "train", "valid"),
			}
			if _, err := bulkUpsert(t, pool, ds, v, records); err != nil {
				t.Fatal(err)
			}
			for key, vec := range map[string]json.RawMessage{"legacy": vector.vec, "valid": vectorJSON("1", "1")} {
				id := recordID(t, pool, v, key)
				if _, err := pool.Exec(ctx, "INSERT INTO embeddings (record_id,embedding_model,embedding) VALUES ($1,'m',$2::text::vector)", id, string(vec)); err != nil {
					t.Fatal(err)
				}
			}

			resp, body := doPost(t, server.URL+"/versions/"+uuidString(v)+":publish", nil)
			if resp.StatusCode != http.StatusUnprocessableEntity {
				t.Errorf("publish with legacy vector: %s %s", resp.Status, body)
			}
			if n := countRows(t, pool, "SELECT count(*) FROM dataset_versions WHERE id=$1 AND status='draft' AND published_at IS NULL AND record_count IS NULL AND version_checksum IS NULL", v); n != 1 {
				t.Error("failed publication changed the draft")
			}

			// A version published by an older release can already contain these vectors.
			if _, err := pool.Exec(ctx, "UPDATE dataset_versions SET status='published', published_at=now() WHERE id=$1", v); err != nil {
				t.Fatal(err)
			}
			resp, body = doPost(t, server.URL+"/search/similar", map[string]any{
				"version_id": uuidString(v), "embedding_model": "m", "query_vector": vectorJSON("1", "1"),
			})
			var result struct {
				Items []struct {
					Key   string  `json:"external_key"`
					Score float64 `json:"score"`
				} `json:"items"`
			}
			if err := json.Unmarshal(body, &result); resp.StatusCode != http.StatusOK || err != nil || len(result.Items) != 1 || result.Items[0].Key != "valid" || result.Items[0].Score != 1 {
				t.Errorf("search on previously published version: %s %s (%v)", resp.Status, body, err)
			}
		})
	}

	// Invalid historical vectors in the same dataset do not block another version.
	clean := newVersion(t, ds, "clean", 5)
	rec := makeRecord(t, "clean", "extreme", "grp", "train", "usable norms")
	if _, err := bulkUpsert(t, pool, ds, clean, []domain.RecordInput{rec}); err != nil {
		t.Fatal(err)
	}
	id := recordID(t, pool, clean, rec.ExternalKey)
	if _, err := pool.Exec(ctx, `INSERT INTO embeddings (record_id,embedding_model,embedding) VALUES
		($1,'subnormal-norm',$2::text::vector), ($1,'large-norm',$3::text::vector)`,
		id, string(vectorJSON("1e-22", "0")), string(vectorJSON("1e19", "0"))); err != nil {
		t.Fatal(err)
	}
	resp, body := doPost(t, server.URL+"/versions/"+uuidString(clean)+":publish", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("publish clean version: %s %s", resp.Status, body)
	}
}

func TestConcurrentEmbeddingBulkCounts(t *testing.T) {
	pool := requireIT(t)
	resetDB(t)
	ds := newDataset(t, "embedding-race")
	v := newVersion(t, ds, "v1", 1)
	r := makeRecord(t, "v1", "r", "grp", "train", "r")
	if _, err := bulkUpsert(t, pool, ds, v, []domain.RecordInput{r}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	vec := vectorJSON("1", "1")
	row := application.EmbeddingRow{RecordID: recordID(t, pool, v, "r"), Model: "m", VectorText: string(vec)}
	first, err := application.EmbeddingBulkInsert(ctx, tx, []application.EmbeddingRow{row})
	if err != nil || first.Inserted != 1 || first.Skipped != 0 {
		t.Fatalf("first writer: %+v, %v", first, err)
	}

	router := httpadapter.NewServer(pool, config.Config{}, slog.Default()).Router()
	result := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		// The package overlaps one pending insertion and includes a new model.
		body := fmt.Sprintf(`{"embeddings":[{"external_key":"r","embedding_model":"m","vector":%s},{"external_key":"r","embedding_model":"new","vector":%s}]}`, vec, vec)
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/versions/"+uuidString(v)+"/embeddings:bulk", strings.NewReader(body))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		result <- rec
	}()
	waitForLockWait(t, ctx, pool, tx.Conn().PgConn().PID())
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	resp := <-result
	var counts struct {
		Inserted int `json:"inserted"`
		Skipped  int `json:"skipped"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &counts); resp.Code != http.StatusOK || err != nil || counts.Inserted != 1 || counts.Skipped != 1 {
		t.Fatalf("overlapping package: HTTP %d %s (%v)", resp.Code, resp.Body, err)
	}
	if got := countRows(t, pool, "SELECT count(*) FROM embeddings WHERE record_id=$1", row.RecordID); got != 2 {
		t.Errorf("stored embeddings: %d, want 2", got)
	}
}
