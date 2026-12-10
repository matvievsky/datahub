-- Old rows may already have lost numeric information. Check them before
-- starting an export. New application writes preserve the source on ingest.
ALTER TABLE public.records ADD COLUMN legacy_payload boolean NOT NULL DEFAULT true;
ALTER TABLE public.records ALTER COLUMN legacy_payload SET DEFAULT false;
CREATE INDEX ix_records_legacy_payload ON public.records (version_id) WHERE legacy_payload;

-- JSONB drops the numeric spelling of e.g. 1e16 and -0.0. Keep the input
-- for records whose JSONB payload cannot reproduce their stored SHA-256.
CREATE TABLE public.record_payload_sources (
    record_id bigint NOT NULL REFERENCES public.records(id) ON DELETE CASCADE,
    content_hash character(64) NOT NULL,
    document json NOT NULL,
    PRIMARY KEY (record_id, content_hash),
    CHECK (encode(sha256(convert_to(document::text, 'UTF8')), 'hex') = lower(content_hash))
);

-- An exact replay may supply a missing document for an old published record.
-- Once present, it has the same immutability rules as the record itself.
CREATE TRIGGER trg_payload_sources_published_guard
    BEFORE UPDATE OR DELETE ON public.record_payload_sources
    FOR EACH ROW EXECUTE FUNCTION public.datahub_guard_published_version();

CREATE VIEW public.readable_records AS
SELECT r.id, r.version_id, r.external_key, r.group_key, r.split,
       COALESCE(s.document->'payload', r.payload::json) AS payload, r.content_hash, r.created_at,
       (r.legacy_payload AND s.record_id IS NULL) AS needs_payload_check
FROM public.records r
LEFT JOIN public.record_payload_sources s
  ON s.record_id = r.id AND s.content_hash = r.content_hash;
