-- The fork's read-only legacy OCR snapshot. Keep chunk text once per extraction.
CREATE TABLE IF NOT EXISTS usl_legacy_ocr_chunks (
    extraction_id TEXT NOT NULL,
    chunk_key TEXT NOT NULL,
    ordinal INTEGER NOT NULL,
    text TEXT NOT NULL,
    checksum TEXT NOT NULL,
    heading_path TEXT NOT NULL,
    first_unit_index INTEGER NOT NULL,
    last_unit_index INTEGER NOT NULL,
    truncated BOOLEAN NOT NULL,
    PRIMARY KEY (extraction_id, chunk_key)
);

CREATE TABLE IF NOT EXISTS usl_legacy_ocr_occurrences (
    occurrence_key TEXT NOT NULL,
    extraction_id TEXT NOT NULL,
    attachment_id BIGINT NOT NULL REFERENCES attachments(id) ON DELETE CASCADE,
    message_id BIGINT NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
    source_id BIGINT NOT NULL REFERENCES sources(id) ON DELETE CASCADE,
    source_part_key TEXT,
    canonical_blob_hash TEXT NOT NULL,
    attachment_role TEXT NOT NULL,
    role_source TEXT NOT NULL,
    profile_id TEXT NOT NULL,
    profile_fingerprint TEXT NOT NULL,
    provider TEXT NOT NULL,
    model TEXT NOT NULL,
    PRIMARY KEY (occurrence_key, extraction_id)
);
CREATE INDEX IF NOT EXISTS idx_usl_legacy_ocr_occurrences_extraction
    ON usl_legacy_ocr_occurrences(extraction_id);

-- Retain the matching legacy authority independently from Docbank consent.
CREATE TABLE IF NOT EXISTS usl_legacy_ocr_consents (
    profile_id TEXT NOT NULL,
    profile_fingerprint TEXT NOT NULL,
    retention_posture TEXT NOT NULL,
    training_posture TEXT NOT NULL,
    consented_at TEXT NOT NULL,
    revoked_at TEXT,
    PRIMARY KEY (profile_id, profile_fingerprint)
);
