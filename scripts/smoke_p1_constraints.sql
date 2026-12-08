-- Phase 1 constraint smoke tests (psql, no variables: this psql build skips
-- :variable interpolation inside quoted strings, so all ids are literals).
-- UUID layout: dataset=...0001, version v1=...0002, version v2=...0003.
-- Identity rows are inserted with OVERRIDING SYSTEM VALUE (rec1 -> id 1,
-- rec-draft -> id 2) so later statements can reference them by literal.
\set ON_ERROR_STOP off

-- ---------------------------------------------------------------- setup
TRUNCATE records, annotations, embeddings, groups, dataset_versions, datasets;

INSERT INTO datasets (id, dataset_key, name, task_type)
VALUES ('00000000-0000-0000-0000-000000000001', 'p1smoke', 'P1 smoke', 'classification');

INSERT INTO dataset_versions (id, dataset_id, version_key, version_number, author)
VALUES ('00000000-0000-0000-0000-000000000002', '00000000-0000-0000-0000-000000000001', 'v1', 1, 'smoke');

INSERT INTO dataset_versions (id, dataset_id, version_key, version_number, author)
VALUES ('00000000-0000-0000-0000-000000000003', '00000000-0000-0000-0000-000000000001', 'v2', 2, 'smoke');

INSERT INTO records (id, version_id, external_key, group_key, split, payload, content_hash)
OVERRIDING SYSTEM VALUE
VALUES (1, '00000000-0000-0000-0000-000000000002', 'rec1', 'grp1', 'train',
        '{"text": "hello world"}', repeat('a', 64));

-- ---------------------------------------------------------------- negative: records
\echo 'CASE split_foo'
INSERT INTO records (version_id, external_key, group_key, split, payload, content_hash)
VALUES ('00000000-0000-0000-0000-000000000002', 'bad1', 'grp1', 'foo', '{"text": "x"}', repeat('b', 64));

\echo 'CASE payload_no_text'
INSERT INTO records (version_id, external_key, group_key, split, payload, content_hash)
VALUES ('00000000-0000-0000-0000-000000000002', 'bad2', 'grp1', 'train', '{"n": 1}', repeat('b', 64));

\echo 'CASE payload_text_number'
INSERT INTO records (version_id, external_key, group_key, split, payload, content_hash)
VALUES ('00000000-0000-0000-0000-000000000002', 'bad3', 'grp1', 'train', '{"text": 42}', repeat('b', 64));

\echo 'CASE payload_text_blank'
INSERT INTO records (version_id, external_key, group_key, split, payload, content_hash)
VALUES ('00000000-0000-0000-0000-000000000002', 'bad4', 'grp1', 'train', '{"text": "   "}', repeat('b', 64));

\echo 'CASE payload_array'
INSERT INTO records (version_id, external_key, group_key, split, payload, content_hash)
VALUES ('00000000-0000-0000-0000-000000000002', 'bad5', 'grp1', 'train', '["text"]', repeat('b', 64));

\echo 'CASE dup_external_key'
INSERT INTO records (version_id, external_key, group_key, split, payload, content_hash)
VALUES ('00000000-0000-0000-0000-000000000002', 'rec1', 'grp1', 'train', '{"text": "again"}', repeat('b', 64));

-- ---------------------------------------------------------------- negative: annotations
\echo 'CASE confidence_above_1'
INSERT INTO annotations (record_id, annotation_type, annotation_key, value, confidence)
VALUES (1, 'label', 'ann-conf', '{"label": "cat"}', 1.2);

\echo 'CASE confidence_below_0'
INSERT INTO annotations (record_id, annotation_type, annotation_key, value, confidence)
VALUES (1, 'label', 'ann-conf2', '{"label": "cat"}', -0.1);

\echo 'CASE dup_annotation_key'
INSERT INTO annotations (record_id, annotation_type, annotation_key, value, confidence)
VALUES (1, 'label', 'ann-key', '{"label": "cat"}', 0.9);
INSERT INTO annotations (record_id, annotation_type, annotation_key, value, confidence)
VALUES (1, 'label', 'ann-key', '{"label": "dog"}', 0.8);

-- ---------------------------------------------------------------- embeddings
-- \set cannot evaluate SQL, so the 384-dim literal lives in a temp view.
CREATE TEMP VIEW p1_vec AS
SELECT ('[' || array_to_string(array(select 0.1 from generate_series(1, 384)), ',') || ']')::vector AS vec;

\echo 'CASE embedding_valid (must succeed)'
INSERT INTO embeddings (record_id, embedding_model, embedding)
VALUES (1, 'model-a', (SELECT vec FROM p1_vec));

\echo 'CASE dup_embedding_same_model'
INSERT INTO embeddings (record_id, embedding_model, embedding)
VALUES (1, 'model-a', (SELECT vec FROM p1_vec));

\echo 'CASE embedding_other_model (must succeed)'
INSERT INTO embeddings (record_id, embedding_model, embedding)
VALUES (1, 'model-b', (SELECT vec FROM p1_vec));

\echo 'CASE embedding_wrong_dims'
INSERT INTO embeddings (record_id, embedding_model, embedding)
VALUES (1, 'model-c', '[1,2,3]'::vector);

-- ---------------------------------------------------------------- groups
\echo 'CASE group_valid (must succeed)'
INSERT INTO groups (dataset_id, group_key, split)
VALUES ('00000000-0000-0000-0000-000000000001', 'grp1', 'train');

\echo 'CASE group_conflicting_split'
INSERT INTO groups (dataset_id, group_key, split)
VALUES ('00000000-0000-0000-0000-000000000001', 'grp1', 'val');

\echo 'CASE group_bad_split'
INSERT INTO groups (dataset_id, group_key, split)
VALUES ('00000000-0000-0000-0000-000000000001', 'grp2', 'foo');

-- ---------------------------------------------------------------- status checks
\echo 'CASE bad_version_status'
INSERT INTO dataset_versions (dataset_id, version_key, version_number, status)
VALUES ('00000000-0000-0000-0000-000000000001', 'v3', 3, 'weird');

-- ---------------------------------------------------------------- publish + immutability
\echo 'CASE publish_version (must succeed)'
UPDATE dataset_versions
SET status = 'published', published_at = now()
WHERE id = '00000000-0000-0000-0000-000000000002';

\echo 'CASE insert_record_published'
INSERT INTO records (version_id, external_key, group_key, split, payload, content_hash)
VALUES ('00000000-0000-0000-0000-000000000002', 'rec-pub', 'grp1', 'train', '{"text": "nope"}', repeat('c', 64));

\echo 'CASE update_record_published'
UPDATE records SET external_key = 'rec1x' WHERE id = 1;

\echo 'CASE delete_record_published'
DELETE FROM records WHERE id = 1;

\echo 'CASE insert_annotation_published'
INSERT INTO annotations (record_id, annotation_type, annotation_key, value, confidence)
VALUES (1, 'label', 'ann-pub', '{"label": "cat"}', 0.5);

\echo 'CASE insert_embedding_published'
INSERT INTO embeddings (record_id, embedding_model, embedding)
VALUES (1, 'model-d', (SELECT vec FROM p1_vec));

\echo 'CASE move_record_into_published'
INSERT INTO records (id, version_id, external_key, group_key, split, payload, content_hash)
OVERRIDING SYSTEM VALUE
VALUES (2, '00000000-0000-0000-0000-000000000003', 'rec-draft', 'grp2', 'test',
        '{"text": "ok"}', repeat('d', 64));
UPDATE records SET version_id = '00000000-0000-0000-0000-000000000002' WHERE id = 2;

\echo 'CASE move_record_out_of_published'
UPDATE records SET version_id = '00000000-0000-0000-0000-000000000003' WHERE id = 1;

\echo 'CASE republish_back_to_draft'
UPDATE dataset_versions SET status = 'draft' WHERE id = '00000000-0000-0000-0000-000000000002';

\echo 'CASE draft_version_still_mutable (must succeed)'
INSERT INTO records (id, version_id, external_key, group_key, split, payload, content_hash)
OVERRIDING SYSTEM VALUE
VALUES (3, '00000000-0000-0000-0000-000000000003', 'rec-draft2', 'grp3', 'val',
        '{"text": "fine"}', repeat('e', 64));

\echo 'SMOKE_DONE'
