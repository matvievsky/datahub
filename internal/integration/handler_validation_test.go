package integration

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/matvievsky/datahub/internal/application"
)

func TestHandlerValidationOrder(t *testing.T) {
	pool := requireIT(t)
	resetDB(t)
	api := apiServer(t, pool)
	version := newVersion(t, newDataset(t, "validation-order"), "v1", 1)
	if _, err := application.PublishVersion(t.Context(), pool, version); err != nil {
		t.Fatal(err)
	}
	const missingID = "00000000-0000-0000-0000-000000000000"
	const immutable = `version is not editable in status "published"; published versions are immutable`
	published := "/versions/" + uuidString(version)
	missing := "/versions/" + missingID
	searchBody := `{"version_id":"` + missingID + `","embedding_model":"m","split":"unknown","query_vector":%s}`

	for _, tc := range []struct {
		name, method, path, body string
		status                   int
		message                  string
	}{
		{"missing dataset before body", "POST", "/datasets/" + missingID + "/versions", "{", 404, "dataset not found"},
		{"invalid version ID before body", "POST", "/versions/bad-id/records:bulk", "{", 400, "invalid identifier format"},
		{"immutable records before body", "POST", published + "/records:bulk", "{", 409, immutable},
		{"immutable embeddings before body", "POST", published + "/embeddings:bulk", "{", 409, immutable},
		{"missing version before limit", "GET", missing + "/records?limit=invalid", "", 404, "version not found"},
		{"missing version before strategy", "GET", missing + "/sample?strategy=invalid", "", 404, "version not found"},
		{"missing version before format", "GET", missing + "/export?format=invalid", "", 404, "version not found"},
		{"vector before split and version", "POST", "/search/similar", fmt.Sprintf(searchBody, "[1]"), 422, "embedding search-query: vector must have 384 dimensions, got 1"},
		{"split before version", "POST", "/search/similar", fmt.Sprintf(searchBody, vectorJSON("1", "0")), 422, "split must be one of train/val/test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), tc.method, api.URL+tc.path, strings.NewReader(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			if tc.body != "" {
				req.Header.Set("Content-Type", "application/json")
			}
			resp, err := api.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			var body struct {
				Error struct {
					Code    int
					Message string
				}
			}
			if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != tc.status || body.Error.Code != tc.status || body.Error.Message != tc.message {
				t.Errorf("HTTP %d, error %+v; want HTTP %d, message %q", resp.StatusCode, body.Error, tc.status, tc.message)
			}
		})
	}
}
