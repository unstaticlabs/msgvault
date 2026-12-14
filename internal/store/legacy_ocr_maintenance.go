package store

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// RetireLegacyOCRProfile withdraws authority for one archived profile. It keeps
// the local derivatives for recovery, but they disappear from subsequent reads.
func (s *Store) RetireLegacyOCRProfile(ctx context.Context, profileID string) (bool, error) {
	if profileID == "" || len(profileID) > 200 {
		return false, errors.New("document profile retirement requires an exact profile ID")
	}
	result, err := s.db.ExecContext(ctx, `UPDATE usl_legacy_ocr_consents SET revoked_at=?
		WHERE profile_id=? AND revoked_at IS NULL`, time.Now().UTC().Format(time.RFC3339Nano), profileID)
	if err != nil {
		return false, fmt.Errorf("retire archived OCR profile: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("count retired archived OCR consents: %w", err)
	}
	return rows != 0, nil
}

// PurgeLegacyOCRByHash removes only local derivatives. The last-reference
// trigger removes the extraction's chunks without touching the original bytes.
func (s *Store) PurgeLegacyOCRByHash(ctx context.Context, canonicalBlobHash string) (int, error) {
	if !validLowerSHA256(canonicalBlobHash) {
		return 0, errors.New("document derivative purge requires an exact lowercase SHA-256")
	}
	extractions := make(map[string]struct{})
	err := s.withTxContext(ctx, func(tx *loggedTx) error {
		rows, err := tx.QueryContext(ctx, `DELETE FROM usl_legacy_ocr_occurrences WHERE canonical_blob_hash=? RETURNING extraction_id`, canonicalBlobHash)
		if err != nil {
			return fmt.Errorf("purge archived OCR occurrences: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var extractionID string
			if err := rows.Scan(&extractionID); err != nil {
				return fmt.Errorf("read purged archived OCR extraction: %w", err)
			}
			extractions[extractionID] = struct{}{}
		}
		return rows.Err()
	})
	if err != nil {
		return 0, err
	}
	return len(extractions), nil
}
