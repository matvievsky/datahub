-- ============================================================================
-- queries.sql — DataHub analytical queries.
--
-- Environment: PostgreSQL 18 + pgvector, dev DB `datahub`:
--   50000 records / 35360 annotations / 10000 embeddings (dim 384);
--   v1 — published (40000 records), v2 — draft (10000 records);
--   groups table: 10000 groups with split (first-writer-wins on import).
--
-- All queries are read-only (SELECT only; no INSERT/UPDATE/DELETE/TRUNCATE).
-- Run:
--   docker compose exec -T db psql -U datahub -d datahub < queries.sql
--   psql -v dataset_key=another_dataset -f queries.sql datahub
-- The default is mlops_incidents. An unknown key stops the report.
--
-- Comments give sample results for mlops_incidents. EXPLAIN.md includes plans
-- for keyset pagination, vector search and aggregation.
-- ============================================================================

\set ON_ERROR_STOP on
\if :{?dataset_key}
\else
    \set dataset_key mlops_incidents
\endif
SELECT id FROM datasets WHERE dataset_key = :'dataset_key' \gset report_dataset_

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
WHERE v.dataset_id = :'report_dataset_id'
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
       canonical.label,
       count(*) AS records
FROM records r
JOIN dataset_versions v ON v.id = r.version_id
JOIN LATERAL (
    SELECT a.value->>'label' AS label
    FROM annotations a
    WHERE a.record_id = r.id AND a.annotator = 'annotator_a' AND a.annotation_type = 'label'
    ORDER BY a.annotation_key
    LIMIT 1
) canonical ON canonical.label IS NOT NULL
WHERE v.dataset_id = :'report_dataset_id'
GROUP BY v.version_key, r.split, canonical.label
ORDER BY v.version_key, r.split, count(*) DESC, canonical.label;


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
WHERE v.dataset_id = :'report_dataset_id'
  AND (SELECT count(DISTINCT a.value->>'label')
       FROM annotations a
       WHERE a.record_id = r.id
         AND a.annotation_type = 'label') > 1
GROUP BY v.version_key
ORDER BY v.version_key;


-- ----------------------------------------------------------------------------
-- Query 3. Compare versions v1 and v2 by external_key: new / gone /
-- changed records. Change is detected via the canonical content_hash
-- (SHA-256 of canonical JSON {group_key, split, payload}): same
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
    SELECT external_key, lower(content_hash) AS content_hash
    FROM records
    WHERE version_id = (SELECT id FROM dataset_versions WHERE dataset_id = :'report_dataset_id' AND version_key = 'v1')
),
v2 AS (
    SELECT external_key, lower(content_hash) AS content_hash
    FROM records
    WHERE version_id = (SELECT id FROM dataset_versions WHERE dataset_id = :'report_dataset_id' AND version_key = 'v2')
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
-- Why deep OFFSET is a poor fit for large tables:
-- OFFSET N forces the DB to read and discard N rows on EVERY page request —
-- the number of skipped rows grows with the offset. Keyset pagination
-- restricts the next page to keys below the cursor. With a fixed split,
-- ix_records_version_split_cursor matches the filter and ordering. The
-- actual two-page query below spans all splits; see its plan in EXPLAIN.md.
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
-- Both pages below use the same snapshot. The second page uses the cursor from
-- the first page of the selected dataset, so fresh imports can have any IDs.
-- ----------------------------------------------------------------------------
WITH version AS (
    SELECT id FROM dataset_versions WHERE dataset_id = :'report_dataset_id' AND version_key = 'v1'
),
first_page AS (
    SELECT id, external_key, group_key, split, created_at
    FROM records
    WHERE version_id = (SELECT id FROM version)
    ORDER BY created_at DESC, id DESC
    LIMIT 100
),
next_page AS (
    SELECT id, external_key, group_key, split, created_at
    FROM records
    WHERE version_id = (SELECT id FROM version)
      AND (created_at, id) < (SELECT created_at, id FROM first_page ORDER BY created_at, id LIMIT 1)
    ORDER BY created_at DESC, id DESC
    LIMIT 100
)
SELECT 1 AS page, * FROM first_page
UNION ALL
SELECT 2 AS page, * FROM next_page
ORDER BY page, created_at DESC, id DESC;


-- ----------------------------------------------------------------------------
-- Query 5. Exact and ANN-eligible cosine Top-10 over the same v1/train rows.
-- The reference is the first cosine-usable embedding by ID in that version and split.
-- Both searches use its model and rank by cosine distance (smallest first).
-- The exact baseline materializes the filtered distances before sorting.
-- The second ordering allows HNSW; PostgreSQL may choose an exact plan for
-- selective filters. BENCH.md contains the separate HNSW recall measurements.
-- Sample result (mlops_incidents, 2026-12-10): both methods returned these
-- external_keys in descending similarity, from 1.0 to 0.9602211690080863:
-- EV-0000004, EV-0036914, EV-0026689, EV-0000724, EV-0012974,
-- EV-0003604, EV-0019674, EV-0035694, EV-0002974, EV-0024079.
-- ----------------------------------------------------------------------------
WITH version AS (
    SELECT id FROM dataset_versions WHERE dataset_id = :'report_dataset_id' AND version_key = 'v1'
),
reference AS (
    SELECT e.embedding, e.embedding_model
    FROM embeddings e
    JOIN records r ON r.id = e.record_id
    WHERE r.version_id = (SELECT id FROM version) AND r.split = 'train'
      AND (e.embedding <=> e.embedding) <> 'NaN'::double precision
    ORDER BY e.id
    LIMIT 1
),
candidates AS NOT MATERIALIZED (
    SELECT r.id, r.external_key, r.split,
           e.embedding <=> (SELECT embedding FROM reference) AS distance
    FROM embeddings e
    JOIN records r ON r.id = e.record_id
    WHERE r.version_id = (SELECT id FROM version) AND r.split = 'train'
      AND e.embedding_model = (SELECT embedding_model FROM reference)
      AND (e.embedding <=> e.embedding) <> 'NaN'::double precision
      AND (e.embedding <=> (SELECT embedding FROM reference)) <> 'NaN'::double precision
),
exact_distances AS MATERIALIZED (SELECT * FROM candidates),
exact_top AS (
    SELECT * FROM exact_distances ORDER BY distance, id LIMIT 10
),
ann_top AS (
    SELECT * FROM candidates ORDER BY distance LIMIT 10
)
SELECT 'exact' AS method, id, external_key, split, 1 - distance AS similarity FROM exact_top
UNION ALL
SELECT 'ann_eligible' AS method, id, external_key, split, 1 - distance AS similarity FROM ann_top
ORDER BY method DESC, similarity DESC, id;
