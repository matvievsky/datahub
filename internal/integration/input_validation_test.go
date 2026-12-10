package integration

import (
	"math"
	"net/http"
	"testing"

	"github.com/matvievsky/datahub/internal/domain"
)

func TestVersionNumberRange(t *testing.T) {
	pool := requireIT(t)
	resetDB(t)
	dataset := newDataset(t, "version-number")
	url := apiServer(t, pool).URL + "/datasets/" + uuidString(dataset) + "/versions"

	resp, body := doPost(t, url, map[string]any{"version_key": "v1", "version_number": int64(math.MaxInt32) + 1})
	if resp.StatusCode != http.StatusUnprocessableEntity && resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("out-of-range version number: %s %s", resp.Status, body)
	}
	resp, body = doPost(t, url, map[string]any{"version_key": "v1", "version_number": math.MaxInt32})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("maximum version number: %s %s", resp.Status, body)
	}
}

func TestBulkRejectsNULInPayload(t *testing.T) {
	pool := requireIT(t)
	resetDB(t)
	dataset := newDataset(t, "nul-payload")
	version := newVersion(t, dataset, "v1", 1)
	url := apiServer(t, pool).URL + "/versions/" + uuidString(version) + "/records:bulk"
	// A literal backslash followed by u0000 is valid text.
	valid := makeRecord(t, "v1", "valid", "g1", "train", `text\u0000`)
	invalid := makeRecord(t, "v1", "invalid", "g2", "train", "text\x00")

	resp, body := doPost(t, url, map[string]any{"records": []domain.RecordInput{valid, invalid}})
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("payload with U+0000: %s %s", resp.Status, body)
	}
	if n := countRows(t, pool, "SELECT count(*) FROM records WHERE version_id=$1", version); n != 0 {
		t.Fatalf("invalid batch persisted %d records", n)
	}
	if n := countRows(t, pool, "SELECT count(*) FROM groups WHERE dataset_id=$1", dataset); n != 0 {
		t.Fatalf("invalid batch persisted %d groups", n)
	}
	resp, body = doPost(t, url, map[string]any{"records": []domain.RecordInput{valid}})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("literal backslash in payload: %s %s", resp.Status, body)
	}
}
