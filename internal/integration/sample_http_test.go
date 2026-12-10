package integration

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	httpadapter "github.com/matvievsky/datahub/internal/adapter/http"
	"github.com/matvievsky/datahub/internal/config"
	"github.com/matvievsky/datahub/internal/domain"
)

func TestSampleHTTP(t *testing.T) {
	pool := requireIT(t)
	resetDB(t)
	ds := newDataset(t, "sample-contract")
	version := newVersion(t, ds, "v1", 1)
	other := newVersion(t, ds, "v2", 2)
	labels := []string{"null", `"red"`, `""`, `"blue"`, "null", `"amber"`, `"blue"`, `"amber"`, `"amber"`, `"blue"`, "null", `"blue"`}
	records := make([]domain.RecordInput, len(labels))
	expected := make(map[string]domain.RecordInput)
	expectedLabel := make(map[string]string)
	for i, label := range labels {
		key := fmt.Sprintf("r%02d", i+1)
		split := "train"
		switch i + 1 {
		case 2, 6, 8, 11:
			split = "val"
		}
		rec := makeRecord(t, "v1", key, key, split, key)
		records[i], expected[key], expectedLabel[key] = rec, rec, label
	}
	if _, err := bulkUpsert(t, pool, ds, version, records); err != nil {
		t.Fatalf("seed sample records: %v", err)
	}
	if _, err := bulkUpsert(t, pool, ds, other, []domain.RecordInput{
		makeRecord(t, "v2", "other", "other", "test", "another version"),
	}); err != nil {
		t.Fatalf("seed other version: %v", err)
	}
	// Include alternate labels by annotator, type and key. r03 has an empty
	// string label; r01, r05 and r11 have no canonical label.
	_, err := pool.Exec(t.Context(), `
		INSERT INTO annotations (record_id, annotation_key, annotation_type, annotator, value)
		SELECT r.id, r.external_key || suffix, kind, annotator, jsonb_build_object('label', label)
		FROM records r JOIN (VALUES
			('r01', '-other', 'label', 'annotator_b', 'ignored'),
			('r02', '-label', 'label', 'annotator_a', 'red'),
			('r03', '-label', 'label', 'annotator_a', ''),
			('r04', '-z', 'label', 'annotator_a', 'later'),
			('r04', '-a', 'label', 'annotator_a', 'blue'),
			('r05', '-other', 'score', 'annotator_a', 'ignored'),
			('r06', '-label', 'label', 'annotator_a', 'amber'),
			('r07', '-label', 'label', 'annotator_a', 'blue'),
			('r08', '-label', 'label', 'annotator_a', 'amber'),
			('r09', '-label', 'label', 'annotator_a', 'amber'),
			('r10', '-label', 'label', 'annotator_a', 'blue'),
			('r12', '-label', 'label', 'annotator_a', 'blue')
		) labels(key, suffix, kind, annotator, label) ON r.external_key = labels.key
		WHERE r.version_id = $1`, version)
	if err != nil {
		t.Fatal(err)
	}
	router := httpadapter.NewServer(pool, config.Config{}, slog.Default()).Router()
	path := "/versions/" + uuidString(version) + "/sample"

	// Ordered keys were captured from the pre-refactor HTTP handler in d99a2ea.
	for _, tc := range []struct{ name, query, strategy, keys string }{
		{"defaults", "", "random", "r06 r10 r09 r05 r04 r02 r08 r11 r01 r07"},
		{"random-seed", "strategy=random&n=5&seed=42", "random", "r08 r10 r04 r06 r09"},
		{"random-filter", "n=3&seed=-7&split=val", "random", "r11 r06 r08"},
		{"one-seat", "strategy=stratified&n=1&seed=42", "stratified", "r05"},
		{"largest-remainder", "strategy=stratified&n=6&seed=42", "stratified", "r11 r08 r05 r06 r10 r07"},
		{"change-seed", "strategy=stratified&n=6&seed=-7", "stratified", "r11 r07 r06 r10 r03 r09"},
		{"stratified-filter", "strategy=stratified&n=5&split=train&seed=42", "stratified", "r07 r05 r09 r12 r01"},
		{"whole-population", "strategy=stratified&n=12&seed=42", "stratified", "r08 r10 r04 r06 r09 r12 r03 r11 r02 r07 r01 r05"},
		{"larger-than-population", "strategy=random&split=val&n=10000&seed=42", "random", "r08 r11 r02 r06"},
		{"empty-split", "strategy=stratified&split=test&n=1", "stratified", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path+"?"+tc.query, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("HTTP %d: %s", rec.Code, rec.Body)
			}
			var result struct {
				N        int    `json:"n"`
				Strategy string `json:"strategy"`
				Items    []struct {
					ID             int64           `json:"id"`
					Key            string          `json:"external_key"`
					GroupKey       string          `json:"group_key"`
					Split          string          `json:"split"`
					Payload        json.RawMessage `json:"payload"`
					Hash           string          `json:"content_hash"`
					CreatedAt      time.Time       `json:"created_at"`
					CanonicalLabel json.RawMessage `json:"canonical_label"`
				} `json:"items"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			if result.Strategy != tc.strategy || result.Items == nil || result.N != len(result.Items) {
				t.Fatalf("invalid sample envelope: %s", rec.Body)
			}
			keys := make([]string, len(result.Items))
			for i, item := range result.Items {
				keys[i] = item.Key
				want, ok := expected[item.Key]
				var payload struct{ Text string }
				if err := json.Unmarshal(item.Payload, &payload); err != nil {
					t.Fatal(err)
				}
				if !ok || fmt.Sprintf("r%02d", item.ID) != item.Key || item.GroupKey != want.GroupKey || item.Split != want.Split ||
					payload.Text != item.Key || item.Hash != want.ContentHash || item.CreatedAt.IsZero() ||
					string(item.CanonicalLabel) != expectedLabel[item.Key] {
					t.Fatalf("unexpected sample item: %+v", item)
				}
			}
			if !slices.Equal(keys, strings.Fields(tc.keys)) {
				t.Errorf("ordered keys: got %s, want %s", strings.Join(keys, " "), tc.keys)
			}
		})
	}

	for _, tc := range []struct {
		query string
		code  int
	}{
		{"n=0", 400}, {"n=-1", 400}, {"n=10001", 400}, {"n=x", 400},
		{"seed=x", 400}, {"seed=9223372036854775808", 400},
		{"strategy=other", 422}, {"split=other", 422},
	} {
		t.Run(tc.query, func(t *testing.T) {
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path+"?"+tc.query, nil))
			if rec.Code != tc.code {
				t.Fatalf("HTTP %d, want %d", rec.Code, tc.code)
			}
		})
	}
}
