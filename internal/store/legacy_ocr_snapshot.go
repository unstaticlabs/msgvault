package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

const legacyOCRSnapshotKey = "usl_legacy_ocr_snapshot_v1"

const legacyOCRSnapshotCount = `SELECT
	(SELECT COUNT(*) FROM usl_legacy_ocr_occurrences),
	(SELECT COUNT(*) FROM usl_legacy_ocr_chunks),
	(SELECT COUNT(*) FROM usl_legacy_ocr_consents)`

// preserveLegacyOCR runs inside the native retirement transaction. The legacy
// migration ledger is written later, so a retry validates the committed counts
// before it can treat the absent legacy tables as a successful retirement.
func (s *Store) preserveLegacyOCR(ctx context.Context, tx *loggedTx, expected bool) error {
	var receipt string
	err := tx.QueryRowContext(ctx, `SELECT value FROM archive_metadata WHERE key=?`, legacyOCRSnapshotKey).Scan(&receipt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var occurrenceCount, chunkCount, consentCount int64
	if err := tx.QueryRowContext(ctx, legacyOCRSnapshotCount).Scan(&occurrenceCount, &chunkCount, &consentCount); err != nil {
		return err
	}
	if receipt != "" {
		if receipt != fmt.Sprintf("%d:%d:%d", occurrenceCount, chunkCount, consentCount) {
			return errors.New("legacy OCR snapshot does not match its recorded row counts")
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) || occurrenceCount != 0 || chunkCount != 0 || consentCount != 0 {
		return errors.New("legacy OCR snapshot has no valid receipt")
	}

	tableExists := `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='document_chunks')`
	if s.IsPostgreSQL() {
		tableExists = `SELECT to_regclass('document_chunks') IS NOT NULL`
	}
	var legacyExists bool
	if err := tx.QueryRowContext(ctx, tableExists).Scan(&legacyExists); err != nil {
		return err
	}
	if !legacyExists {
		if expected {
			return errors.New("legacy OCR data or its snapshot is missing from schema 32")
		}
		return nil
	}
	if s.IsPostgreSQL() {
		if _, err := tx.ExecContext(ctx, `LOCK TABLE document_extraction_heads, document_chunks IN SHARE MODE`); err != nil {
			return err
		}
	}
	var hasPublishedText bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM document_extraction_heads h
		JOIN document_chunks c ON c.extraction_id=h.extraction_id
	)`).Scan(&hasPublishedText); err != nil {
		return err
	}
	if hasPublishedText {
		if s.IsPostgreSQL() {
			// Both insert statements must see the same authorities and chunks.
			if _, err := tx.ExecContext(ctx, `LOCK TABLE attachments, messages,
				document_occurrences, document_extractions, document_extraction_profiles,
				document_provider_consents, document_index_state IN SHARE MODE`); err != nil {
				return err
			}
		}
		if err := copyLegacyOCR(ctx, tx); err != nil {
			return err
		}
	}
	if err := tx.QueryRowContext(ctx, legacyOCRSnapshotCount).Scan(&occurrenceCount, &chunkCount, &consentCount); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO archive_metadata (key,value) VALUES (?,?)`,
		legacyOCRSnapshotKey, fmt.Sprintf("%d:%d:%d", occurrenceCount, chunkCount, consentCount))
	return err
}

func copyLegacyOCR(ctx context.Context, tx *loggedTx) error {
	// Reuse the retired reader's profile precedence and eligibility rules. Each
	// copied occurrence must still refer to the same live attachment and owner.
	_, err := tx.ExecContext(ctx, `INSERT INTO usl_legacy_ocr_occurrences (
		occurrence_key, extraction_id, attachment_id, message_id, source_id,
		source_part_key, canonical_blob_hash, attachment_role, role_source,
		profile_id, profile_fingerprint, provider, model
	)
	SELECT o.occurrence_key, h.extraction_id, a.id, m.id, m.source_id,
		o.source_part_key, h.canonical_blob_hash, o.attachment_role, o.role_source,
		p.id, p.fingerprint, p.provider, p.model
	FROM document_extraction_heads h
	JOIN document_extractions e ON e.id=h.extraction_id AND e.state='ready'
		AND e.profile_id=h.profile_id AND e.canonical_blob_hash=h.canonical_blob_hash
		AND e.extraction_input_key=h.extraction_input_key
	JOIN document_extraction_profiles p ON p.id=h.profile_id
	JOIN document_provider_consents c ON c.profile_id=p.id
	JOIN document_occurrences o ON o.canonical_blob_hash=h.canonical_blob_hash
	JOIN attachments a ON a.id=o.attachment_id AND a.message_id=o.message_id
	JOIN messages m ON m.id=o.message_id AND m.source_id=o.source_id
	CROSS JOIN document_index_state ds
	WHERE EXISTS (SELECT 1 FROM document_chunks dc WHERE dc.extraction_id=h.extraction_id)
	AND `+legacyOCROccurrenceValidity())
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO usl_legacy_ocr_consents (
		profile_id, profile_fingerprint, retention_posture, training_posture, consented_at
	)
	SELECT c.profile_id, c.profile_fingerprint, c.retention_posture, c.training_posture, CAST(c.consented_at AS TEXT)
	FROM document_provider_consents c WHERE EXISTS (
		SELECT 1 FROM usl_legacy_ocr_occurrences o
		WHERE o.profile_id=c.profile_id AND o.profile_fingerprint=c.profile_fingerprint
	)`)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO usl_legacy_ocr_chunks (
		extraction_id, chunk_key, ordinal, text, checksum, heading_path,
		first_unit_index, last_unit_index, truncated
	)
	SELECT d.extraction_id, d.chunk_key, d.ordinal, d.text, d.checksum,
		CAST(d.heading_path AS TEXT), d.first_unit_index, d.last_unit_index, d.truncated
	FROM document_chunks d WHERE EXISTS (
		SELECT 1 FROM usl_legacy_ocr_occurrences o WHERE o.extraction_id=d.extraction_id
	)`)
	return err
}

func legacyOCRRoleScope(alias, includeInline string) string {
	return "(" + alias + ".attachment_role = 'standalone' OR (" + alias + ".attachment_role = 'inline' AND " + includeInline + " = TRUE))"
}

func legacyOCROccurrenceValidity() string {
	const consentName = "c"
	const profile, head, attachment, message, state = "p", "h", "a", "m", "ds"

	return profile + `.enabled = TRUE
		AND ` + profile + `.retired_at IS NULL
		AND ` + consentName + `.profile_fingerprint = ` + profile + `.fingerprint
		AND ` + consentName + `.retention_posture = ` + profile + `.retention_posture
		AND ` + consentName + `.training_posture = ` + profile + `.training_posture
		AND ` + legacyOCRRoleScope("o", profile+".include_inline") + `
		AND ` + legacyOCRRoleScope(attachment, profile+".include_inline") + `
		AND ` + attachment + `.attachment_role = o.attachment_role
		AND ` + legacyOCRRoleScope(attachment, "COALESCE((SELECT include_inline FROM document_extraction_profiles WHERE id = ds.target_profile_id), FALSE)") + `
		AND o.role_source IN ('mime_disposition', 'provider_explicit', 'importer_semantics', 'raw_mime_repair')
		AND ` + attachment + `.role_source IN ('mime_disposition', 'provider_explicit', 'importer_semantics', 'raw_mime_repair')
		AND ` + LiveMessagesWhere(message, true) + `
		AND (` + attachment + `.content_hash = ` + head + `.canonical_blob_hash
		     OR (COALESCE(` + attachment + `.content_hash, '') = ''
		         AND ` + attachment + `.storage_path =
		             SUBSTR(` + head + `.canonical_blob_hash, 1, 2) || '/' || ` + head + `.canonical_blob_hash))
		AND (
		    ` + head + `.profile_id = ` + state + `.target_profile_id
		    OR (
		        NOT EXISTS (
		            SELECT 1
		            FROM document_extraction_heads target_head
		            JOIN document_extraction_profiles target_profile
		              ON target_profile.id = target_head.profile_id
		            JOIN document_provider_consents target_consent
		              ON target_consent.profile_id = target_profile.id
		            WHERE target_head.canonical_blob_hash = ` + head + `.canonical_blob_hash
		              AND target_head.profile_id = ` + state + `.target_profile_id
		              AND target_profile.enabled = TRUE
		              AND target_profile.retired_at IS NULL
		              AND ` + legacyOCRRoleScope(attachment, "target_profile.include_inline") + `
		              AND target_consent.profile_fingerprint = target_profile.fingerprint
		              AND target_consent.retention_posture = target_profile.retention_posture
		              AND target_consent.training_posture = target_profile.training_posture
		        )
		        AND NOT EXISTS (
		            SELECT 1
		            FROM document_extractions target_terminal
		            WHERE target_terminal.profile_id = ` + state + `.target_profile_id
		              AND target_terminal.canonical_blob_hash = ` + head + `.canonical_blob_hash
		              AND target_terminal.extraction_input_key = ` + head + `.extraction_input_key
		              AND target_terminal.state = 'terminal'
		        )
		        AND NOT EXISTS (
		            SELECT 1
		            FROM document_extraction_heads fallback_head
		            JOIN document_extraction_profiles fallback_profile
		              ON fallback_profile.id = fallback_head.profile_id
		            JOIN document_provider_consents fallback_consent
		              ON fallback_consent.profile_id = fallback_profile.id
		            WHERE fallback_head.canonical_blob_hash = ` + head + `.canonical_blob_hash
		              AND fallback_profile.enabled = TRUE
		              AND fallback_profile.retired_at IS NULL
		              AND ` + legacyOCRRoleScope(attachment, "fallback_profile.include_inline") + `
		              AND fallback_consent.profile_fingerprint = fallback_profile.fingerprint
		              AND fallback_consent.retention_posture = fallback_profile.retention_posture
		              AND fallback_consent.training_posture = fallback_profile.training_posture
		              AND (
			          fallback_consent.consented_at > ` + consentName + `.consented_at
			          OR (fallback_consent.consented_at = ` + consentName + `.consented_at
					  AND fallback_profile.id > p.id)
		              )
		        )
		    )
	)`
}
