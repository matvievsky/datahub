package integration

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/matvievsky/datahub/internal/application"
	"github.com/matvievsky/datahub/internal/domain"
)

func TestConflictingHashesInSameBulk(t *testing.T) {
	pool := requireIT(t)
	resetDB(t)
	ds := newDataset(t, "same-bulk")
	v := newVersion(t, ds, "v1", 1)
	first := makeRecord(t, "v1", "same", "grp", "train", "first")
	second := makeRecord(t, "v1", "same", "grp", "train", "second")
	other := makeRecord(t, "v1", "other", "grp", "train", "independent")
	batch := []domain.RecordInput{first, other, first, second}
	counts, err := bulkUpsert(t, pool, ds, v, batch)
	var conflict *application.BulkConflictError
	if !errors.As(err, &conflict) || counts != (application.UpsertCounts{Skipped: 1, Conflicts: 1}) {
		t.Fatalf("counts=%+v error=%v", counts, err)
	}
	expected := []application.ConflictEntry{{ExternalKey: first.ExternalKey, StoredHash: first.ContentHash, PackageHash: second.ContentHash}}
	if !slices.Equal(conflict.Details, expected) {
		t.Fatalf("conflict details = %+v, want %+v", conflict.Details, expected)
	}

	server := apiServer(t, pool)
	resp, body := doPost(t, server.URL+"/versions/"+uuidString(v)+"/records:bulk", map[string]any{"records": batch})
	var envelope struct {
		Error struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
		Conflicts []application.ConflictEntry `json:"conflicts"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		t.Fatal(err)
	}
	const message = "bulk upsert conflict: different content_hash values for the same external_key; the whole package was rolled back"
	if resp.StatusCode != http.StatusConflict || envelope.Error.Code != http.StatusConflict || envelope.Error.Message != message || !slices.Equal(envelope.Conflicts, expected) {
		t.Fatalf("conflicting HTTP bulk returned %s %s", resp.Status, body)
	}
	if got := countRows(t, pool, `SELECT count(*) FROM records WHERE version_id=$1`, v); got != 0 {
		t.Fatalf("conflicting package committed %d rows", got)
	}
}

// Wait for the second backend to reach its conflicting lock before committing
// the first transaction. This controls the interleaving without timing sleeps.
func waitForLockWait(t *testing.T, ctx context.Context, pool *pgxpool.Pool, blocker uint32) {
	t.Helper()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var blocked bool
		err := pool.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1 FROM pg_stat_activity WHERE $1::integer = ANY(pg_blocking_pids(pid))
		)`, int64(blocker)).Scan(&blocked)
		if err != nil {
			t.Fatalf("checking lock wait: %v", err)
		}
		if blocked {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal("transaction failed to block before deadline")
		case <-ticker.C:
		}
	}
}

func TestPublishIncludesUncommittedWriter(t *testing.T) {
	pool := requireIT(t)
	resetDB(t)
	ds := newDataset(t, "publish-with-writer")
	v := newVersion(t, ds, "v1", 1)
	r := makeRecord(t, "v1", "late", "grp", "train", "pending")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx, `INSERT INTO groups (dataset_id, group_key, split) VALUES ($1,$2,$3)`, ds, r.GroupKey, r.Split); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO records (version_id, external_key, group_key, split, payload, content_hash)
		VALUES ($1,$2,$3,$4,$5::jsonb,$6)`, v, r.ExternalKey, r.GroupKey, r.Split, r.Payload, r.ContentHash); err != nil {
		t.Fatal(err)
	}

	type result struct {
		state application.VersionState
		err   error
	}
	done := make(chan result, 1)
	go func() {
		st, err := application.PublishVersion(ctx, pool, v)
		done <- result{st, err}
	}()
	waitForLockWait(t, ctx, pool, tx.Conn().PgConn().PID())
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	res := <-done
	count, checksum := checksumOf(t, pool, v)
	if res.err != nil || count != 1 || res.state.RecordCount != count || res.state.VersionChecksum != checksum || !res.state.PublishedAt.Valid {
		t.Fatalf("publish state=%+v err=%v, expected count=%d checksum=%s and a timestamp", res.state, res.err, count, checksum)
	}
}

func TestBulkWaitsForConcurrentGroupClaim(t *testing.T) {
	pool := requireIT(t)
	resetDB(t)
	ds := newDataset(t, "parallel-groups")
	v1 := newVersion(t, ds, "v1", 1)
	v2 := newVersion(t, ds, "v2", 2)
	first := makeRecord(t, "v1", "one", "shared", "train", "first")
	other := makeRecord(t, "v2", "two", "shared", "test", "second")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := application.RecordBulkUpsert(ctx, tx, ds, v1, []domain.RecordInput{first}); err != nil {
		t.Fatalf("first bulk: %v", err)
	}
	secondTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		defer secondTx.Rollback(context.Background())
		_, err := application.RecordBulkUpsert(ctx, secondTx, ds, v2, []domain.RecordInput{other})
		if err == nil {
			err = secondTx.Commit(ctx)
		}
		done <- err
	}()
	waitForLockWait(t, ctx, pool, tx.Conn().PgConn().PID())
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	err = <-done
	var invalid *domain.AppError
	if !errors.As(err, &invalid) || invalid.Code != domain.CodeValidation {
		t.Fatalf("conflicting group claim returned %v", err)
	}
	if got := countRows(t, pool, `SELECT count(*) FROM records WHERE version_id = $1`, v2); got != 0 {
		t.Fatalf("rejected group claim committed %d rows", got)
	}
}
