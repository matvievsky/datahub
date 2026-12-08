-- Phase 1 schema verification (read-only)
\echo '=== EXTENSIONS ==='
SELECT extname FROM pg_extension WHERE extname = 'vector';

\echo '=== TABLES ==='
SELECT table_name FROM information_schema.tables
WHERE table_schema = 'public' AND table_type = 'BASE TABLE' ORDER BY 1;

\echo '=== INDEXES (public) ==='
SELECT indexname FROM pg_indexes WHERE schemaname = 'public' ORDER BY 1;

\echo '=== CURSOR INDEX DEF ==='
SELECT indexdef FROM pg_indexes
WHERE schemaname = 'public' AND indexname = 'ix_records_version_split_cursor';

\echo '=== HNSW INDEX DEF ==='
SELECT indexdef FROM pg_indexes
WHERE schemaname = 'public' AND indexname = 'ix_embeddings_embedding_hnsw';

\echo '=== CONSTRAINTS ==='
SELECT conname, contype
FROM pg_constraint
WHERE connamespace = 'public'::regnamespace
ORDER BY contype, conname;

\echo '=== TRIGGERS (non-internal) ==='
SELECT tgname, tgrelid::regclass AS table
FROM pg_trigger
WHERE NOT tgisinternal
ORDER BY tgrelid::regclass::text, tgname;
