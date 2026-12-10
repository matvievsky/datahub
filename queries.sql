-- ============================================================================
-- queries.sql — DataHub analytical queries (TP §8).
--
-- Environment: PostgreSQL 18 + pgvector, dev DB `datahub`:
--   50000 records / 35360 annotations / 10000 embeddings (dim 384);
--   v1 — published (40000 records), v2 — draft (10000 records);
--   groups table: 10000 groups with split (first-writer-wins on import).
--
-- All queries are read-only (SELECT only; no INSERT/UPDATE/DELETE/TRUNCATE).
-- Run:
--   docker compose exec -T db psql -U datahub -d datahub < queries.sql
--   (or psql -f queries.sql against the datahub DB)
--
-- Dev-DB results for each query are included as comments below the query text
-- (verified 2026-12-09). Execution plans for three queries (keyset pagination,
-- vector search, aggregation) with EXPLAIN (ANALYZE, BUFFERS) and brief notes
-- — see EXPLAIN.md.
-- ============================================================================


-- ----------------------------------------------------------------------------
-- Query 1. Record count per version and split; share of records having at
-- least one annotation (labeling coverage).
--
-- Why LATERAL + EXISTS instead of LEFT JOIN annotations: a record can have
-- several annotations (annotator_a + annotator_b — 360 such records), and
-- LEFT JOIN would duplicate record rows and inflate count(*) (on the dev DB
-- that would give 50360 rows instead of 50000). EXISTS does one index probe
-- on ix_annotations_record_id per record with no fan-out.
--
-- Result (dev DB):
--   version|split|records|annotated_records|annotated_pct
--   v1     |test |    4028 |              2812 |         69.81
--   v1     |train|   31964 |             22399 |         70.08
--   v1     |val  |    4008 |              2789 |         69.59
--   v2     |test |     976 |               684 |         70.08
--   v2     |train|    8104 |              5671 |         69.98
--   v2     |val  |     920 |               645 |         70.11
--   (35000 of 50000 records labeled = 70.0%, see DATA_QUALITY.md)
-- ----------------------------------------------------------------------------
SELECT v.version_key,
       r.split,
       count(*)                                              AS records,
       count(*) FILTER (WHERE h.has_annotation)              AS annotated_records,
       round(100.0 * count(*) FILTER (WHERE h.has_annotation) / count(*), 2)
           AS annotated_pct
FROM dataset_versions v
JOIN records r ON r.version_id = v.id
JOIN LATERAL (
    SELECT EXISTS (SELECT 1 FROM annotations a WHERE a.record_id = r.id)
        AS has_annotation
) h ON TRUE
GROUP BY v.version_key, r.split
ORDER BY v.version_key, r.split;


-- ----------------------------------------------------------------------------
-- Query 2. Label distribution per version and split.
--
-- Canonical record label — the label from annotator_a (type label, first by
-- annotation_key; same logic as GET /versions/{id}/sample). Records without
-- such a label are excluded from the distribution (INNER JOIN cut 15000
-- records lacking an annotator_a annotation; annotated share — query 1).
--
-- Result (dev DB), version|split|label|records:
--   v1|train: inference_latency 6938, data_quality 5580, gpu_memory 4004,
--             service_error 2637, training_instability 2181, data_drift 1059
--   v1|val:   inference_latency 806, data_quality 736, gpu_memory 499,
--             service_error 348, training_instability 271, data_drift 129
--   v1|test:  inference_latency 886, data_quality 657, gpu_memory 440,
--             service_error 345, training_instability 321, data_drift 163
--   v2|train: inference_latency 1772, data_quality 1400, gpu_memory 983,
--             service_error 736, training_instability 528, data_drift 252
--   v2|val:   data_quality 189, inference_latency 178, gpu_memory 119,
--             service_error 85, training_instability 51, data_drift 23
--   v2|test:  inference_latency 193, data_quality 171, gpu_memory 109,
--             training_instability 98, service_error 75, data_drift 38
-- ----------------------------------------------------------------------------
SELECT v.version_key,
       r.split,
       a.value->>'label' AS label,
       count(*)          AS records
FROM records r
JOIN dataset_versions v ON v.id = r.version_id
JOIN annotations a
  ON a.record_id = r.id
 AND a.annotator = 'annotator_a'
 AND a.annotation_type = 'label'
GROUP BY v.version_key, r.split, a.value->>'label'
ORDER BY v.version_key, r.split, count(*) DESC, a.value->>'label';


-- ----------------------------------------------------------------------------
-- Query 2b. Records with conflicting labels: more than one distinct label
-- value among ALL annotators (annotator_a + annotator_b). A conflict is
-- annotator disagreement, not a duplicate of a single label.
--
-- Result (dev DB):
--   total:      206 conflicting records
--   by version: v1 — 166, v2 — 40
--   (each record has at most one annotator_a label, so the canonical label
--    is always uniquely defined; see DATA_QUALITY.md)
-- ----------------------------------------------------------------------------
SELECT v.version_key,
       count(*) AS conflicting_records
FROM records r
JOIN dataset_versions v ON v.id = r.version_id
WHERE (SELECT count(DISTINCT a.value->>'label')
       FROM annotations a
       WHERE a.record_id = r.id
         AND a.annotation_type = 'label') > 1
GROUP BY v.version_key
ORDER BY v.version_key;


-- ----------------------------------------------------------------------------
-- Query 3. Compare versions v1 and v2 by external_key: new / gone /
-- changed records. Change is detected via the canonical content_hash
-- (SHA-256 of canonical JSON {group_key, split, payload}, TP §5): same
-- external_key with different content_hash means changed content.
--
-- Result (dev DB):
--   new_in_v2|gone_from_v1|changed_content|unchanged
--            0|        30000|           10000|         0
--   Interpretation: v2 (draft, 10000 records) repeats 10000 external_keys
--   from v1, but payload content changed for all shared keys (content_hash
--   differs); 30000 v1 records are absent from v2; v2 has no fully new keys.
-- ----------------------------------------------------------------------------
WITH v1 AS (
    SELECT external_key, content_hash
    FROM records
    WHERE version_id = (SELECT id FROM dataset_versions WHERE version_key = 'v1')
),
v2 AS (
    SELECT external_key, content_hash
    FROM records
    WHERE version_id = (SELECT id FROM dataset_versions WHERE version_key = 'v2')
)
SELECT
    (SELECT count(*) FROM v2
      WHERE external_key NOT IN (SELECT external_key FROM v1))       AS new_in_v2,
    (SELECT count(*) FROM v1
      WHERE external_key NOT IN (SELECT external_key FROM v2))       AS gone_from_v1,
    (SELECT count(*) FROM v1 JOIN v2 USING (external_key)
      WHERE v1.content_hash <> v2.content_hash)                      AS changed_content,
    (SELECT count(*) FROM v1 JOIN v2 USING (external_key)
      WHERE v1.content_hash =  v2.content_hash)                      AS unchanged;


-- ----------------------------------------------------------------------------
-- Query 4. Keyset pagination: stable ordering
-- created_at DESC, id DESC; page = LIMIT N, cursor = (created_at, id) of the
-- last row of the previous page.
--
-- Why deep OFFSET is a poor fit for large tables (TP §8):
-- OFFSET N forces the DB to read and discard N rows on EVERY page request —
-- cost grows linearly with the page number (on the dev DB
-- OFFSET 39000 LIMIT 100 — seq scan + sort of ~40k rows, ~84 ms,
-- see EXPLAIN.md). Keyset pagination seeks the cursor position directly:
-- with a fixed split it uses index ix_records_version_split_cursor
-- (version_id, split, created_at DESC, id DESC) — ~3 ms regardless of depth.
-- Also, OFFSET pagination "drifts" under concurrent inserts/deletes (rows
-- shift between pages — duplicates and gaps); keyset does not.
--
-- Result (dev DB), page 1 (top-5):
--   id   | external_key |  group_key  | split |          created_at
--   90101| EV-0039999   | INC-0009999 | train | 2026-12-09 08:14:15.693568+00
--   90100| EV-0039998   | INC-0009999 | train | 2026-12-09 08:14:15.693568+00
--   90099| EV-0039997   | INC-0009999 | train | 2026-12-09 08:14:15.693568+00
--   90098| EV-0039996   | INC-0009999 | train | 2026-12-09 08:14:15.693568+00
--   90097| EV-0039995   | INC-0009998 | test  | 2026-12-09 08:14:15.693568+00
--   (all created_at equal: the records came in one import batch, so ordering
--    within "one timestamp" is set by tie-breaker id DESC)
--
-- Page 2 by cursor = last row of page 1
-- (created_at '2026-12-09 08:14:15.693568+00', id 90002) — first row
-- 90001 | EV-0039899 | INC-0009974 | train (verified).
--
-- In the app the cursor is passed via bind params $1 (created_at), $2 (id);
-- below — literal values from a dev-DB run as an example.
-- ----------------------------------------------------------------------------

-- Page 1 (no cursor):
SELECT id, external_key, group_key, split, created_at
FROM records
WHERE version_id = (SELECT id FROM dataset_versions WHERE version_key = 'v1')
ORDER BY created_at DESC, id DESC
LIMIT 100;

-- Page N (by cursor — last row of the previous page):
SELECT id, external_key, group_key, split, created_at
FROM records
WHERE version_id = (SELECT id FROM dataset_versions WHERE version_key = 'v1')
  AND (created_at, id) < ('2026-12-09 08:14:15.693568+00'::timestamptz, 90002::bigint)
ORDER BY created_at DESC, id DESC
LIMIT 100;


-- ----------------------------------------------------------------------------
-- Query 5. Top-K search by cosine similarity (pgvector, operator <=> is
-- cosine DISTANCE; similarity = 1 - distance). Filters: version (v1)
-- and split (train). Query vector — first embedding by id (deterministic;
-- in production the vector comes from the API request).
--
-- Exact search with filters (query 5a): plan — Seq Scan records (filter
-- split='train': 40068 rows across all versions) → Hash Join with
-- dataset_versions (v1) → 31964 records → Nested Loop: 31964 index probes
-- on embeddings via uq_embeddings_record_id_embedding_model (6394 of them
-- have an embedding) → top-N heapsort → LIMIT 10. Execution Time 26.7 ms
-- (warm cache; ~169 ms on a cold run), Buffers: shared hit=74191. The HNSW
-- index is not used: with a selective filter (v1+train ≈ 64% of the table)
-- ANN search with post-filter does not guarantee exactly K results, and the
-- planner considers exact search more predictable (details — EXPLAIN.md;
-- ef_search tuning and recall@K — phase 5, TP §13).
--
-- Result (dev DB), top-10, id|external_key|split|similarity:
--   50106|EV-0000004|train|1                       (the query vector itself)
--   87016|EV-0036914|train|0.9629016805559902
--   76791|EV-0026689|train|0.9617324758092312
--   50826|EV-0000724|train|0.9611029957738927
--   63076|EV-0012974|train|0.9610383200954895
--   53706|EV-0003604|train|0.9608547377841101
--   69776|EV-0019674|train|0.9606080961046228
--   85796|EV-0035694|train|0.9605450320406272
--   53076|EV-0002974|train|0.9604005503773858
--   74181|EV-0024079|train|0.9602211690080863
--
-- ANN search without filters (query 5b): the scalar-subquery form in
-- ORDER BY activates HNSW index ix_embeddings_embedding_hnsw (Index Scan,
-- Order By: embedding <=> (InitPlan).col1) — Execution Time 0.43 ms (warm
-- cache; ~5.9 ms cold), Buffers: shared hit=991 — vs exact search with
-- filters at 26.7 ms / 74191 buffers.
-- Ordering comparison (by id): ANN top-10 without filters = 50106, 87016,
-- 76791, 98796, 50826, 63076, 53706, 69776, 85796, 53076 — the same
-- similarity order as exact search (5a), plus record 98796 (EV-0008694, v2,
-- train, similarity 0.9614934634717305) inserted at position 4: it is cut
-- by the v1+train filter, and EV-0024079 (0.96022) drops out of top-10.
-- I.e. filters trim the ANN ordering without changing it.
--
-- pgvector detail: the CTE+JOIN form (JOIN q ON TRUE, as in 5a) does not
-- activate HNSW — the distance expression depends on a join column and is
-- not pushed into the index; the plan degrades to Seq Scan + top-N heapsort
-- (~4.8 ms). For index activation the distance in ORDER BY must be
-- computable before the scan: a scalar subquery or a bind parameter (API
-- POST /search/similar passes the vector as $1::vector — same constant semantics).
-- ----------------------------------------------------------------------------

-- 5a. Exact Top-K search with version and split filters:
WITH q AS (
    SELECT embedding FROM embeddings ORDER BY id LIMIT 1
)
SELECT r.id,
       r.external_key,
       r.split,
       1 - (e.embedding <=> q.embedding) AS similarity
FROM embeddings e
JOIN records r ON r.id = e.record_id
JOIN dataset_versions v ON v.id = r.version_id AND v.version_key = 'v1'
JOIN q ON TRUE
WHERE r.split = 'train'
ORDER BY e.embedding <=> q.embedding
LIMIT 10;

-- 5b. ANN Top-K without filters (order comparison; plan — HNSW):
SELECT e.record_id,
       1 - (e.embedding <=> (SELECT embedding FROM embeddings ORDER BY id LIMIT 1)) AS similarity
FROM embeddings e
ORDER BY e.embedding <=> (SELECT embedding FROM embeddings ORDER BY id LIMIT 1)
LIMIT 10;