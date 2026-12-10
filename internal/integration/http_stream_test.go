package integration

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestJSONBodyMustEndAfterOneValue(t *testing.T) {
	pool := requireIT(t)
	resetDB(t)
	api := apiServer(t, pool)
	const body = `{"dataset_key":"single-json","name":"single JSON","task_type":"text"}`
	for _, suffix := range []string{" garbage", "\n{}", "]", "null"} {
		resp, err := api.Client().Post(api.URL+"/datasets", "application/json", strings.NewReader(body+suffix))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("suffix %q: HTTP %d, want 400", suffix, resp.StatusCode)
		}
	}
	if got := countRows(t, pool, "SELECT count(*) FROM datasets WHERE dataset_key='single-json'"); got != 0 {
		t.Errorf("invalid requests created %d datasets", got)
	}
	resp, err := api.Client().Post(api.URL+"/datasets", "application/json", strings.NewReader(body+"\r\n \t"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Errorf("trailing whitespace: HTTP %d, want 201", resp.StatusCode)
	}
}

func TestExportSignalsStreamFailure(t *testing.T) {
	pool := requireIT(t)
	resetDB(t)
	v := newVersion(t, newDataset(t, "export-failure"), "v1", 1)

	// A temporary view on one connection supplies a SQL error on the first
	// read, or a row scan error after one successfully exported record.
	cfg := pool.Config()
	cfg.MaxConns = 1
	fixture, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fixture.Close)
	_, err = fixture.Exec(t.Context(), `
		CREATE TEMP TABLE fail_export (fail_at int);
		INSERT INTO fail_export VALUES (0);
		CREATE TEMP VIEW readable_records AS
		SELECT i::bigint AS id, v.id AS version_id, 'k' || i AS external_key,
		       CASE WHEN i <> fail_at THEN 'g' END AS group_key, 'train' AS split,
		       CASE WHEN fail_at = 0 THEN to_json(('bad-' || fail_at)::int) ELSE '{"text":"ok"}'::json END AS payload,
		       repeat('a',64) AS content_hash, false AS needs_payload_check
		FROM dataset_versions v CROSS JOIN generate_series(1,2) i CROSS JOIN fail_export`)
	if err != nil {
		t.Fatal(err)
	}
	api := apiServer(t, fixture)
	url := api.URL + "/versions/" + uuidString(v) + "/export"
	t.Run("empty split", func(t *testing.T) {
		resp, body := doGet(t, url+"?split=val")
		if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "application/x-ndjson" || len(body) != 0 {
			t.Fatalf("want empty JSONL, got HTTP %d %q", resp.StatusCode, body)
		}
	})
	t.Run("before first row", func(t *testing.T) {
		resp, body := doGet(t, url)
		var failure struct{ Error struct{ Code int } }
		if resp.StatusCode != 500 || resp.Header.Get("Content-Type") != "application/json" ||
			json.Unmarshal(body, &failure) != nil || failure.Error.Code != 500 {
			t.Fatalf("want JSON error before stream starts, got HTTP %d %q", resp.StatusCode, body)
		}
	})

	if _, err := fixture.Exec(t.Context(), "UPDATE fail_export SET fail_at=2"); err != nil {
		t.Fatal(err)
	}
	t.Run("after first row", func(t *testing.T) {
		resp, err := api.Client().Get(url)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		var row struct {
			ExternalKey string `json:"external_key"`
		}
		if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "application/x-ndjson" ||
			!bytes.HasSuffix(body, []byte("\n")) || json.Unmarshal(body, &row) != nil || row.ExternalKey != "k1" {
			t.Fatalf("want first JSONL row, got HTTP %d %q", resp.StatusCode, body)
		}
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("incomplete HTTP stream: got %v, want unexpected EOF", err)
		}
	})
}
