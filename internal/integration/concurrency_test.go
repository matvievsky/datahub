package integration

// Phase 6 (PLAN.md "Own tests", concurrency): publish race and parallel
// bulk of one package. No sleep magic — barriers (channel closes) for
// maximum simultaneity; the final state must be consistent, no deadlocks
// and no partial state allowed.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/matvievsky/datahub/internal/application"
	"github.com/matvievsky/datahub/internal/domain"
)

// TestPublishRaceConsistentState: two goroutines publish one draft
// version simultaneously. Both successes (idempotency) OR one success +
// one error are allowed; the result is consistent: version published,
// record_count and version_checksum match an independently computed reference.
func TestPublishRaceConsistentState(t *testing.T) {
	pool := requireIT(t)
	resetDB(t)
	ctx := context.Background()
	ds := newDataset(t, "it-publish-race")

	for iter := 0; iter < 5; iter++ {
		vKey := fmt.Sprintf("v%d", iter)
		vid := newVersion(t, ds, vKey, iter+1)
		recs := make([]domain.RecordInput, 0, 100)
		for i := 0; i < 100; i++ {
			recs = append(recs, makeRecord(t, vKey, fmt.Sprintf("k%03d", i), fmt.Sprintf("G%02d", i%5), "train", fmt.Sprintf("race %d %d", iter, i)))
		}
		if _, _, err := bulkUpsert(t, pool, ds, vid, recs); err != nil {
			t.Fatalf("iter %d: bulk: %v", iter, err)
		}

		results := make([]application.VersionState, 2)
		errs := make([]error, 2)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for g := 0; g < 2; g++ {
			wg.Add(1)
			go func(g int) {
				defer wg.Done()
				<-start // barrier: maximum simultaneity
				results[g], errs[g] = application.PublishVersion(ctx, pool, vid)
			}(g)
		}
		close(start)
		wg.Wait()

		okCount := 0
		for g := 0; g < 2; g++ {
			if errs[g] == nil {
				okCount++
				if results[g].Status != "published" {
					t.Fatalf("iter %d: goroutine %d returned status %q", iter, g, results[g].Status)
				}
			}
		}
		if okCount == 0 {
			t.Fatalf("iter %d: both publishes failed: %v / %v", iter, errs[0], errs[1])
		}
		if okCount == 2 && results[0].VersionChecksum != results[1].VersionChecksum {
			t.Fatalf("iter %d: successful publishes disagree on checksum: %s vs %s", iter, results[0].VersionChecksum, results[1].VersionChecksum)
		}

		// Result is consistent with the independently computed checksum.
		var status string
		var count int64
		var checksum string
		if err := pool.QueryRow(ctx,
			`SELECT status, COALESCE(record_count, 0), COALESCE(version_checksum, '') FROM dataset_versions WHERE id = $1`,
			vid).Scan(&status, &count, &checksum); err != nil {
			t.Fatalf("iter %d: version state: %v", iter, err)
		}
		if status != "published" {
			t.Fatalf("iter %d: status = %q, want published", iter, status)
		}
		wantCount, wantSum := checksumOf(t, pool, vid)
		if wantCount != 100 {
			t.Fatalf("iter %d: record_count = %d, want 100", iter, wantCount)
		}
		if count != wantCount || checksum != wantSum {
			t.Fatalf("iter %d: stored (%d, %s) != computed (%d, %s)", iter, count, checksum, wantCount, wantSum)
		}
		for g := 0; g < 2; g++ {
			if errs[g] == nil && results[g].VersionChecksum != checksum {
				t.Fatalf("iter %d: returned checksum %s != stored %s", iter, results[g].VersionChecksum, checksum)
			}
		}
	}
}

// checksumOf independently recomputes record_count and version_checksum
// (sha256-hex over "external_key|content_hash\n" lines sorted by
// external_key COLLATE "C") — reference for the publish race.
func checksumOf(t *testing.T, pool *pgxpool.Pool, versionID pgtype.UUID) (int64, string) {
	t.Helper()
	rows, err := pool.Query(context.Background(),
		`SELECT external_key, content_hash FROM records WHERE version_id = $1 ORDER BY external_key COLLATE "C"`, versionID)
	if err != nil {
		t.Fatalf("checksum query: %v", err)
	}
	defer rows.Close()
	h := sha256.New()
	var n int64
	for rows.Next() {
		var ek, ch string
		if err := rows.Scan(&ek, &ch); err != nil {
			t.Fatalf("checksum scan: %v", err)
		}
		h.Write([]byte(ek))
		h.Write([]byte("|"))
		h.Write([]byte(ch))
		h.Write([]byte("\n"))
		n++
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("checksum rows: %v", err)
	}
	return n, hex.EncodeToString(h.Sum(nil))
}

// TestParallelBulkNoDuplicates: two goroutines load one package of 100
// records simultaneously. Result: exactly 100 rows without duplicates,
// each goroutine's counts cover the whole package, no partial state.
func TestParallelBulkNoDuplicates(t *testing.T) {
	pool := requireIT(t)
	resetDB(t)
	ctx := context.Background()
	ds := newDataset(t, "it-bulk-race")

	for iter := 0; iter < 5; iter++ {
		vKey := fmt.Sprintf("v%d", iter)
		vid := newVersion(t, ds, vKey, iter+1)
		recs := make([]domain.RecordInput, 0, 100)
		hashes := make([]string, 0, 100)
		for i := 0; i < 100; i++ {
			r := makeRecord(t, vKey, fmt.Sprintf("k%03d", i), fmt.Sprintf("G%02d", i%10), "train", fmt.Sprintf("bulk %d %d", iter, i))
			recs = append(recs, r)
			hashes = append(hashes, r.ContentHash)
		}

		type result struct {
			counts   application.UpsertCounts
			conflict *application.ConflictResult
			err      error
		}
		results := make([]result, 2)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for g := 0; g < 2; g++ {
			wg.Add(1)
			go func(g int) {
				defer wg.Done()
				<-start // barrier: maximum simultaneity
				tx, err := pool.Begin(ctx)
				if err != nil {
					results[g].err = err
					return
				}
				counts, conflict, err := application.RecordBulkUpsert(ctx, tx, ds, vid, recs)
				switch {
				case err != nil:
					tx.Rollback(ctx)
				case conflict != nil:
					tx.Rollback(ctx) // package rejected entirely
				default:
					err = tx.Commit(ctx)
				}
				results[g] = result{counts, conflict, err}
			}(g)
		}
		close(start)
		wg.Wait()

		for g := 0; g < 2; g++ {
			r := results[g]
			if r.err != nil {
				t.Fatalf("iter %d g%d: %v", iter, g, r.err)
			}
			if r.conflict != nil {
				t.Fatalf("iter %d g%d: unexpected conflict: %v", iter, g, r.conflict)
			}
			if r.counts.Inserted+r.counts.Skipped+r.counts.Conflicts != 100 {
				t.Fatalf("iter %d g%d: counts %+v do not cover the package of 100", iter, g, r.counts)
			}
		}

		// Exactly 100 rows, no duplicates, no partial state: every hash comes
		// from the package (the post-check in RecordBulkUpsert guarantees this).
		var rows, distinct int
		if err := pool.QueryRow(ctx,
			`SELECT count(*), count(DISTINCT external_key) FROM records WHERE version_id = $1`, vid).Scan(&rows, &distinct); err != nil {
			t.Fatalf("iter %d: count: %v", iter, err)
		}
		if rows != 100 || distinct != 100 {
			t.Fatalf("iter %d: rows=%d distinct=%d, want 100/100", iter, rows, distinct)
		}
		var bad int
		if err := pool.QueryRow(ctx,
			`SELECT count(*) FROM records WHERE version_id = $1 AND content_hash::text <> ALL($2::text[])`, vid, hashes).Scan(&bad); err != nil {
			t.Fatalf("iter %d: hash check: %v", iter, err)
		}
		if bad != 0 {
			t.Fatalf("iter %d: %d rows with hashes outside the package (partial state)", iter, bad)
		}
	}
}
