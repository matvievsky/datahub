package integration

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/matvievsky/datahub/internal/application"
	"github.com/matvievsky/datahub/internal/domain"
)

func TestExportedNumericPayloadCanBeReimported(t *testing.T) {
	pool := requireIT(t)
	resetDB(t)
	ctx := context.Background()
	dataset := newDataset(t, "json-numbers")
	source := newVersion(t, dataset, "source", 1)
	target := newVersion(t, dataset, "target", 2)
	server := apiServer(t, pool)
	sourceURL := server.URL + "/versions/" + uuidString(source)
	targetURL := server.URL + "/versions/" + uuidString(target)

	input := domain.RecordInput{
		ExternalKey: "numbers", GroupKey: "group", Split: "train",
		Payload: json.RawMessage(`{"text":"incident","numbers":[1e16,-0.0,10000000000000000,123.0]}`),
	}
	hash, err := domain.ContentHash(input.GroupKey, input.Split, input.Payload)
	if err != nil {
		t.Fatal(err)
	}
	input.ContentHash = strings.ToUpper(hash)
	batch := func(row domain.RecordInput) any { return map[string]any{"records": []domain.RecordInput{row}} }
	resp, body := doPost(t, sourceURL+"/records:bulk", batch(input))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("bulk: %s %s", resp.Status, body)
	}
	if countRows(t, pool, "SELECT count(*) FROM records WHERE version_id=$1 AND content_hash=$2", source, hash) != 1 {
		t.Error("new draft did not store the lowercase content hash")
	}
	sourceState, err := application.PublishVersion(ctx, pool, source)
	if err != nil {
		t.Fatal(err)
	}
	wantSum := fmt.Sprintf("%x", sha256.Sum256([]byte(input.ExternalKey+"|"+hash+"\n")))
	if sourceState.VersionChecksum != wantSum {
		t.Errorf("checksum for uppercase input: got %s, want %s", sourceState.VersionChecksum, wantSum)
	}
	resp, original := doGet(t, sourceURL+"/export")
	if resp.StatusCode != http.StatusOK {
		t.Fatal(resp.Status)
	}
	var row domain.RecordInput
	if err := json.Unmarshal(original, &row); err != nil {
		t.Fatal(err)
	}
	if row.ContentHash != hash {
		t.Errorf("exported content hash: got %s, want %s", row.ContentHash, hash)
	}
	resp, body = doPost(t, targetURL+"/records:bulk", batch(row))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("import of exported row: %s %s", resp.Status, body)
	}

	// The draft copy can still be changed. Drop its source to simulate a
	// pre-migration record that was already published when the CLI is replayed.
	id := recordID(t, pool, target, input.ExternalKey)
	if _, err := pool.Exec(ctx, "DELETE FROM record_payload_sources WHERE record_id=$1", id); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "UPDATE records SET legacy_payload=true WHERE id=$1", id); err != nil {
		t.Fatal(err)
	}
	// This version was published before source documents were introduced.
	if _, err := pool.Exec(ctx, `UPDATE dataset_versions SET status='published', published_at=now(),
		record_count=1, version_checksum=$2 WHERE id=$1`, target, wantSum); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO record_payload_sources(record_id,content_hash,document) VALUES ($1,$2,'{}')`, id, hash); err == nil {
		t.Fatal("accepted a document whose SHA-256 disagrees with the stored hash")
	}
	resp, body = doGet(t, targetURL+"/export")
	if resp.StatusCode != http.StatusConflict || !strings.Contains(string(body), "re-import") {
		t.Fatalf("export with missing legacy source: %s %s", resp.Status, body)
	}
	input.ContentHash = hash // hex case is irrelevant on replay
	counts, err := bulkUpsert(t, pool, dataset, target, []domain.RecordInput{input})
	if err != nil || counts.Skipped != 1 {
		t.Fatalf("replay of legacy record: %+v, %v", counts, err)
	}
	if _, err := pool.Exec(ctx, "DELETE FROM record_payload_sources WHERE record_id=$1", id); err == nil {
		t.Fatal("deleted the verified JSON source of a published record")
	}
	_, restored := doGet(t, targetURL+"/export")
	var recovered domain.RecordInput
	if err := json.Unmarshal(restored, &recovered); err != nil || string(row.Payload) != string(recovered.Payload) || row.ContentHash != recovered.ContentHash {
		t.Fatalf("restored export differs: %s (%v)", restored, err)
	}
	retry, err := application.PublishVersion(ctx, pool, target)
	if err != nil || retry.VersionChecksum != wantSum {
		t.Fatalf("published checksum after replay: %v, %v", retry, err)
	}
}

func TestPublishChecksStoredRecordContent(t *testing.T) {
	pool := requireIT(t)
	resetDB(t)
	ctx := t.Context()
	ds := newDataset(t, "publish-stored-content")
	server := apiServer(t, pool)
	input := domain.RecordInput{
		ExternalKey: "incident", GroupKey: "group", Split: "train",
		Payload: json.RawMessage(`{"text":"incident","measurement":-0.0}`),
	}
	hash, err := domain.ContentHash(input.GroupKey, input.Split, input.Payload)
	if err != nil {
		t.Fatal(err)
	}
	input.ContentHash = hash
	if _, err := pool.Exec(ctx, "INSERT INTO groups(dataset_id,group_key,split) VALUES($1,$2,$3)", ds, input.GroupKey, input.Split); err != nil {
		t.Fatal(err)
	}
	for i, tc := range []struct {
		name       string
		legacy     bool
		storedHash string
		wantError  string
	}{
		{"missing numeric source", true, strings.ToUpper(hash), "re-import"},
		{"incorrect stored hash", false, strings.Repeat("0", 64), "content_hash mismatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := newVersion(t, ds, tc.name, i+1)
			url := server.URL + "/versions/" + uuidString(v)
			// A legacy record has only JSONB, which loses the sign of -0.0.
			if _, err := pool.Exec(ctx, `INSERT INTO records(version_id,external_key,group_key,split,payload,content_hash,legacy_payload)
				VALUES($1,$2,$3,$4,$5::jsonb,$6,$7)`, v, input.ExternalKey, input.GroupKey, input.Split, input.Payload, tc.storedHash, tc.legacy); err != nil {
				t.Fatal(err)
			}
			resp, body := doPost(t, url+":publish", nil)
			if resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(string(body), tc.wantError) {
				t.Fatalf("publish: %s %s", resp.Status, body)
			}
			if countRows(t, pool, `SELECT count(*) FROM dataset_versions v JOIN records r ON r.version_id=v.id
				WHERE v.id=$1 AND v.status='draft' AND v.published_at IS NULL AND v.record_count IS NULL
				  AND v.version_checksum IS NULL AND r.content_hash=$2`, v, tc.storedHash) != 1 {
				t.Fatal("failed publication changed the draft or its record hash")
			}
			if !tc.legacy {
				return
			}
			resp, body = doPost(t, url+"/records:bulk", map[string]any{"records": []domain.RecordInput{input}})
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("re-import: %s %s", resp.Status, body)
			}
			resp, body = doPost(t, url+":publish", nil)
			var state application.VersionState
			wantSum := fmt.Sprintf("%x", sha256.Sum256([]byte(input.ExternalKey+"|"+hash+"\n")))
			if resp.StatusCode != http.StatusOK || json.Unmarshal(body, &state) != nil || state.Status != "published" || state.RecordCount != 1 || state.VersionChecksum != wantSum {
				t.Fatalf("publish after re-import: %s %s", resp.Status, body)
			}
			resp, body = doGet(t, url+"/export")
			var row domain.RecordInput
			if resp.StatusCode != http.StatusOK || json.Unmarshal(body, &row) != nil || row.ContentHash != hash {
				t.Fatalf("export after publication: %s %s", resp.Status, body)
			}
			if got, err := domain.ContentHash(row.GroupKey, row.Split, row.Payload); err != nil || got != hash {
				t.Fatalf("exported numeric payload changed: %s (%v)", body, err)
			}
		})
	}
}

func TestPublishLegacyMixedCaseHashes(t *testing.T) {
	pool := requireIT(t)
	resetDB(t)
	ctx := t.Context()
	ds := newDataset(t, "hash-case")
	historical := newVersion(t, ds, "v1", 1)
	draft := newVersion(t, ds, "v2", 2)
	api := apiServer(t, pool)
	input := domain.RecordInput{
		ExternalKey: "same", GroupKey: "group", Split: "train",
		Payload: json.RawMessage(`{"text":"incident","measurement":-0.0}`),
	}
	hash, err := domain.ContentHash(input.GroupKey, input.Split, input.Payload)
	if err != nil {
		t.Fatal(err)
	}
	input.ContentHash = hash
	mixed := strings.ToUpper(hash[:32]) + hash[32:]
	for _, v := range []pgtype.UUID{historical, draft} {
		if _, err := bulkUpsert(t, pool, ds, v, []domain.RecordInput{input}); err != nil {
			t.Fatal(err)
		}
		// Earlier versions stored the spelling supplied by the caller in both tables.
		id := recordID(t, pool, v, input.ExternalKey)
		if _, err := pool.Exec(ctx, "UPDATE records SET content_hash=$2 WHERE id=$1", id, mixed); err != nil {
			t.Fatal(err)
		}
		if tag, err := pool.Exec(ctx, "UPDATE record_payload_sources SET content_hash=$2 WHERE record_id=$1", id, mixed); err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("seed legacy numeric source: %v, %v", tag, err)
		}
	}

	sum := func(hash string) string {
		return fmt.Sprintf("%x", sha256.Sum256([]byte(input.ExternalKey+"|"+hash+"\n")))
	}
	if _, err := pool.Exec(ctx, `UPDATE dataset_versions SET status='published', published_at=now(),
		record_count=1, version_checksum=$2 WHERE id=$1`, historical, sum(mixed)); err != nil {
		t.Fatal(err)
	}
	if counts, err := bulkUpsert(t, pool, ds, historical, []domain.RecordInput{input}); err != nil || counts.Skipped != 1 {
		t.Fatalf("lowercase replay of historical hash: %+v, %v", counts, err)
	}
	for _, tc := range []struct {
		id       pgtype.UUID
		wantHash string
	}{{historical, mixed}, {draft, hash}} {
		published, err := application.PublishVersion(ctx, pool, tc.id)
		if err != nil || published.VersionChecksum != sum(tc.wantHash) {
			t.Fatalf("publish: checksum=%s, want %s, error=%v", published.VersionChecksum, sum(tc.wantHash), err)
		}
		resp, body := doGet(t, api.URL+"/versions/"+uuidString(tc.id)+"/export")
		var row domain.RecordInput
		if resp.StatusCode != 200 || json.Unmarshal(body, &row) != nil || row.ContentHash != tc.wantHash {
			t.Fatalf("export: HTTP %d %s", resp.StatusCode, body)
		}
		gotHash, err := domain.ContentHash(row.GroupKey, row.Split, row.Payload)
		if err != nil || gotHash != hash || sum(row.ContentHash) != published.VersionChecksum {
			t.Fatalf("exported numeric payload or published checksum changed: %s (%v)", body, err)
		}
	}
}
