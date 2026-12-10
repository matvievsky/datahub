package integration

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"testing"

	"github.com/matvievsky/datahub/internal/domain"
)

func TestStratifiedSampleQuotas(t *testing.T) {
	pool := requireIT(t)
	resetDB(t)
	ds := newDataset(t, "sample-quotas")
	server := apiServer(t, pool)
	type stratum struct {
		label string
		size  int
		want  int
	}
	for i, tc := range []struct {
		name   string
		strata []stratum
		n      int
		seed   int
	}{
		{"unlabeled wins tied remainder", []stratum{{"a", 60, 3}, {"b", 30, 1}, {"", 10, 1}}, 5, 42},
		{"singleton wins final seat", []stratum{{"c", 97, 48}, {"b", 1, 1}, {"a", 2, 1}}, 50, -7},
		{"only one of two tied labels wins", []stratum{{"b", 3, 0}, {"a", 3, 1}, {"c", 4, 1}}, 2, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := fmt.Sprintf("v%d", i+1)
			version := newVersion(t, ds, key, i+1)
			var records []domain.RecordInput
			want := map[string]int{}
			for _, s := range tc.strata {
				if s.want > 0 {
					want[s.label] = s.want
				}
				group := s.label
				if group == "" {
					group = "unlabeled"
				}
				for j := 0; j < s.size; j++ {
					records = append(records, makeRecord(t, key, fmt.Sprintf("%s-%d", group, j), group, "train", "sample"))
				}
			}
			if _, err := bulkUpsert(t, pool, ds, version, records); err != nil {
				t.Fatal(err)
			}
			_, err := pool.Exec(t.Context(), `
				INSERT INTO annotations (record_id, annotation_key, annotation_type, annotator, value)
				SELECT id, id::text, 'label', 'annotator_a', jsonb_build_object('label', group_key)
				FROM records WHERE version_id = $1 AND group_key <> 'unlabeled'`, version)
			if err != nil {
				t.Fatal(err)
			}

			url := fmt.Sprintf("%s/versions/%s/sample?strategy=stratified&n=%d&seed=%d", server.URL, uuidString(version), tc.n, tc.seed)
			resp, body := doGet(t, url)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("sample: %s %s", resp.Status, body)
			}
			var result struct {
				Items []struct {
					Label string `json:"canonical_label"` // JSON null decodes to the empty stratum
				} `json:"items"`
			}
			if err := json.Unmarshal(body, &result); err != nil {
				t.Fatal(err)
			}
			got := map[string]int{}
			for _, item := range result.Items {
				got[item.Label]++
			}
			if !maps.Equal(got, want) {
				t.Fatalf("sample quota by label = %v, want %v", got, want)
			}
		})
	}
}
