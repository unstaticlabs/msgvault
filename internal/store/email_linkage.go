package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"

	"go.kenn.io/msgvault/internal/mime"
)

func (s *Store) extractEmailLinkageTx(ctx context.Context, tx *loggedTx, messageID int64, raw []byte, format string, existingMessage bool) error {
	var messageType string
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(NULLIF(lower(message_type), ''), 'email') FROM messages WHERE id = ?`, messageID).Scan(&messageType); err != nil {
		return err
	}
	if format != messageRawFormatMIME || messageType != MessageTypeEmail {
		result, err := tx.ExecContext(ctx, `DELETE FROM email_linkage_facts WHERE message_id = ?`, messageID)
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err != nil || changed == 0 {
			return err
		}
		return s.bumpDerivedDataRevision(tx)
	}
	sum := sha256.Sum256(raw)
	fingerprint := hex.EncodeToString(sum[:])
	var version int
	var oldFingerprint string
	var hasSeed bool
	err := tx.QueryRowContext(ctx, `SELECT extraction_version, raw_sha256, EXISTS (SELECT 1 FROM email_work_seeds WHERE live_message_id = ?) FROM email_linkage_facts WHERE message_id = ?`, messageID, messageID).Scan(&version, &oldFingerprint, &hasSeed)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil && version == mime.EmailLinkageVersion && oldFingerprint == fingerprint && hasSeed {
		return nil
	}
	_, err = s.storeEmailLinkageTx(ctx, tx, messageID, mime.ExtractEmailLinkage(raw), fingerprint, existingMessage)
	return err
}

func (s *Store) storeEmailLinkageTx(ctx context.Context, tx *loggedTx, messageID int64, evidence mime.EmailLinkage, fingerprint string, existingMessage bool) (bool, error) {
	// Preserve the existing fact bytes so rereading identical evidence is not a change.
	encoded, err := json.Marshal(evidence, json.Deterministic(true), jsontext.EscapeForHTML(true), jsontext.EscapeForJS(true))
	if err != nil {
		return false, err
	}
	var oldFacts string
	err = tx.QueryRowContext(ctx, `SELECT facts FROM email_linkage_facts WHERE message_id = ?`, messageID).Scan(&oldFacts)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	factsChanged := errors.Is(err, sql.ErrNoRows) || oldFacts != string(encoded)
	allocated, err := ensureEmailWorkSeed(boundQuerier{ctx: ctx, q: tx}, messageID)
	if err != nil {
		return false, err
	}
	changed := allocated || factsChanged
	if _, err := tx.ExecContext(ctx, `INSERT INTO email_linkage_facts (message_id, extraction_version, outcome, facts, raw_sha256)
 VALUES (?, ?, ?, ?, ?) ON CONFLICT(message_id) DO UPDATE SET extraction_version = excluded.extraction_version,
 outcome = excluded.outcome, facts = excluded.facts, raw_sha256 = excluded.raw_sha256`, messageID, evidence.Version, evidence.Outcome, string(encoded), fingerprint); err != nil {
		return false, err
	}
	// New messages are already published by the append boundary. Only edits
	// to previously visible evidence invalidate the existing cache population.
	if changed && existingMessage {
		return true, s.bumpDerivedDataRevision(tx)
	}
	return changed, nil
}

// EmailLinkageEvidence returns saved explicit facts; a missing extraction stays
// distinguishable from a complete extraction with no identifiers.
func (s *Store) EmailLinkageEvidence(ctx context.Context, messageID int64) (mime.EmailLinkage, bool, error) {
	var encoded string
	err := s.db.QueryRowContext(ctx, `SELECT facts FROM email_linkage_facts WHERE message_id = ?`, messageID).Scan(&encoded)
	if errors.Is(err, sql.ErrNoRows) {
		return mime.EmailLinkage{}, false, nil
	}
	if err != nil {
		return mime.EmailLinkage{}, false, err
	}
	var evidence mime.EmailLinkage
	if err := json.Unmarshal([]byte(encoded), &evidence); err != nil {
		return mime.EmailLinkage{}, false, fmt.Errorf("decode email linkage: %w", err)
	}
	return evidence, true, nil
}

// EmailLinkageBackfill reports one resumable, source-pinned extraction batch.
type EmailLinkageBackfill struct {
	Processed     int   `json:"processed"`
	Changed       int   `json:"changed"`
	LastMessageID int64 `json:"last_message_id"`
	Done          bool  `json:"done"`
}

// BackfillEmailLinkage extracts archived MIME without provider access. Facts,
// actual-change revision and checkpoint commit together. Corrupt/oversized raw
// messages get an incomplete outcome and cannot strand later messages.
func (s *Store) BackfillEmailLinkage(ctx context.Context, sourceID int64, limit int) (*EmailLinkageBackfill, error) {
	if sourceID < 1 || limit < 1 || limit > 1000 {
		return nil, errors.New("email linkage backfill requires a positive source and batch size from 1 to 1000")
	}
	if err := s.requireSyncSource(sourceID); err != nil {
		return nil, err
	}
	result := &EmailLinkageBackfill{}
	err := s.withTxContext(ctx, func(tx *loggedTx) error {
		// Match native maintenance's sources-before-checkpoints table order.
		// ROW EXCLUSIVE is compatible with ordinary writers, including fenced syncs.
		if s.IsPostgreSQL() {
			if _, err := tx.ExecContext(ctx, "LOCK TABLE sources IN ROW EXCLUSIVE MODE"); err != nil {
				return err
			}
		}
		// Reserve SQLite's writer slot before checkpoint/prior-fact reads.
		if !s.IsPostgreSQL() {
			if _, err := tx.ExecContext(ctx, `UPDATE embedding_change_clock SET sequence = sequence WHERE singleton = 1`); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO email_linkage_checkpoints (source_id, extraction_version, last_message_id) VALUES (?, ?, 0) ON CONFLICT(source_id, extraction_version) DO NOTHING`, sourceID, mime.EmailLinkageVersion); err != nil {
			return err
		}
		checkpointSQL := `SELECT last_message_id FROM email_linkage_checkpoints WHERE source_id = ? AND extraction_version = ?`
		checkpointSQL += s.dialect.SelectForUpdate()
		if err := tx.QueryRowContext(ctx, checkpointSQL, sourceID, mime.EmailLinkageVersion).Scan(&result.LastMessageID); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT m.id FROM messages m WHERE m.source_id = ? AND COALESCE(NULLIF(lower(m.message_type),''),'email')='email' AND (m.id > ? OR NOT EXISTS (SELECT 1 FROM email_linkage_facts f WHERE f.message_id = m.id AND f.extraction_version = ?) OR NOT EXISTS (SELECT 1 FROM email_work_seeds seed WHERE seed.live_message_id = m.id)) ORDER BY m.id LIMIT ?`, sourceID, result.LastMessageID, mime.EmailLinkageVersion, limit+1)
		if err != nil {
			return err
		}
		var ids []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		scanErr := rows.Err()
		_ = rows.Close()
		if scanErr != nil {
			return scanErr
		}
		result.Done = len(ids) <= limit
		ids = ids[:min(len(ids), limit)]
		for _, id := range ids {
			// PersistMessage also holds message before raw and seed/FK rows.
			// Locking raw first can deadlock on a legacy missing-seed message.
			if s.IsPostgreSQL() {
				if err := s.lockMessageForRecipientWrite(boundQuerier{ctx: ctx, q: tx}, id); err != nil {
					return err
				}
			}
			rawSQL := `SELECT CASE WHEN length(raw_data) <= ? THEN raw_data ELSE NULL END, compression, length(raw_data), raw_format FROM message_raw WHERE message_id = ?`
			rawSQL += s.dialect.SelectForUpdate()
			var compressed []byte
			var compression sql.NullString
			var storedSize int64
			var format sql.NullString
			rawErr := tx.QueryRowContext(ctx, rawSQL, mime.EmailLinkageMaxBytes, id).Scan(&compressed, &compression, &storedSize, &format)
			if rawErr != nil && !errors.Is(rawErr, sql.ErrNoRows) {
				return rawErr
			}
			evidence := mime.EmailLinkage{Version: mime.EmailLinkageVersion, Outcome: "size_limit"}
			fingerprint := ""
			switch {
			case errors.Is(rawErr, sql.ErrNoRows):
				evidence.Outcome = "missing_raw"
			case !format.Valid || format.String != messageRawFormatMIME:
				evidence.Outcome = "unsupported_raw"
			case storedSize <= mime.EmailLinkageMaxBytes:
				limitErr := errors.New("email linkage raw size limit")
				raw, _, decodeErr := decodeMessageRawBounded(compressed, compression, mime.EmailLinkageMaxBytes, limitErr)
				if errors.Is(decodeErr, limitErr) {
					evidence.Outcome = "size_limit"
				} else if decodeErr != nil {
					evidence.Outcome = "invalid_raw"
				} else {
					evidence = mime.ExtractEmailLinkage(raw)
					sum := sha256.Sum256(raw)
					fingerprint = hex.EncodeToString(sum[:])
				}
			}
			changed, err := s.storeEmailLinkageTx(ctx, tx, id, evidence, fingerprint, true)
			if err != nil {
				return err
			}
			result.Processed++
			if changed {
				result.Changed++
			}
			result.LastMessageID = max(result.LastMessageID, id)
		}
		_, err = tx.ExecContext(ctx, `UPDATE email_linkage_checkpoints SET last_message_id = ? WHERE source_id = ? AND extraction_version = ?`, result.LastMessageID, sourceID, mime.EmailLinkageVersion)
		return err
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// Email linkage indexes the identifiers an archived email names in its
// headers and attached originals (email_link_keys). messages.email_linkage_outcome
// IS NULL marks an email whose keys are not derived yet; the repair pass
// fills it in, the way account_path works for account attribution.
const (
	emailLinkageRawFormat = "mime"

	// emailLinkagePendingPredicate selects emails whose keys are still pending.
	// idx_messages_email_linkage_pending repeats it verbatim so the planner
	// matches the repair query to that partial index.
	emailLinkagePendingPredicate = `email_linkage_outcome IS NULL AND COALESCE(message_type, '') IN ('', 'email')`

	emailLinkagePendingPageQuery = `SELECT id FROM messages
	WHERE source_id = ? AND ` + emailLinkagePendingPredicate + ` AND id > ?
	ORDER BY id LIMIT ?`
)

var errEmailLinkageRawTooLarge = errors.New("email linkage raw exceeds decode limit")

// EmailLinkageRepairSummary counts committed rows in a pending repair pass.
// Incomplete rows keep their extraction outcome and do not block later rows.
type EmailLinkageRepairSummary struct {
	Scanned    int64
	Incomplete int64
}

// emailLinkageInput tells refreshEmailLinkageTx where the identifiers come
// from, the way deliveryInput does for attribution. The zero value reads the
// stored raw message.
type emailLinkageInput struct {
	extracted *mime.EmailLinkKeys
	// unsupported means a non-MIME payload now holds the raw message.
	unsupported bool
	// emailChecked means the caller already knows the row is an email, so the
	// refresh skips its own message-type lookup.
	emailChecked bool
}

// emailLinkageForRaw reads the identifiers of a payload a write holds. Only a
// MIME payload has any; a write that stores another format records that.
func emailLinkageForRaw(format string, raw []byte) emailLinkageInput {
	if format != emailLinkageRawFormat {
		return emailLinkageInput{unsupported: true}
	}
	linkage := mime.ExtractEmailLinkKeys(raw)
	return emailLinkageInput{extracted: &linkage}
}

// refreshEmailLinkageTx is the one owner of email_link_keys and
// messages.email_linkage_outcome. It rewrites a message's keys from input and
// reports whether the outcome is incomplete. The caller holds the message row.
func (s *Store) refreshEmailLinkageTx(ctx context.Context, tx *loggedTx, messageID int64, input emailLinkageInput) (bool, error) {
	var err error
	if !input.emailChecked {
		var messageType sql.NullString
		err = tx.QueryRowContext(ctx, `SELECT message_type FROM messages WHERE id = ?`, messageID).Scan(&messageType)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("read linkage message: %w", err)
		}
		if !IsEmailMessageType(messageType.String) {
			_, err := tx.ExecContext(ctx, `DELETE FROM email_link_keys WHERE message_id = ?`, messageID)
			return false, err
		}
	}
	linkage := mime.EmailLinkKeys{}
	switch {
	case input.extracted != nil:
		linkage = *input.extracted
	case input.unsupported:
		linkage.Outcome = "unsupported_raw"
	default:
		linkage, err = s.storedEmailLinkage(ctx, tx, messageID)
		if err != nil {
			return false, err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM email_link_keys WHERE message_id = ?`, messageID); err != nil {
		return false, err
	}
	for _, keys := range []struct {
		kind   string
		values []string
	}{
		{"reply", linkage.Replies}, {"reference", linkage.References}, {"attached", linkage.AttachedOriginals},
	} {
		for _, value := range keys.values {
			if _, err := tx.ExecContext(ctx, `INSERT INTO email_link_keys (message_id, kind, value) VALUES (?, ?, ?)`,
				messageID, keys.kind, value); err != nil {
				return false, fmt.Errorf("insert linkage key: %w", err)
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE messages SET email_linkage_outcome = ? WHERE id = ?`, linkage.Outcome, messageID); err != nil {
		return false, fmt.Errorf("record linkage outcome: %w", err)
	}
	return linkage.Outcome != "complete", nil
}

// storedEmailLinkage extracts identifiers from the stored raw message.
// Outcomes other than complete say why the raw could not be read. A later raw
// write for the message derives its keys again, which clears missing_raw and
// unsupported_raw.
func (s *Store) storedEmailLinkage(ctx context.Context, tx *loggedTx, messageID int64) (mime.EmailLinkKeys, error) {
	var compressed []byte
	var format string
	var compression sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT raw_data, raw_format, compression FROM message_raw WHERE message_id = ?`, messageID).
		Scan(&compressed, &format, &compression)
	linkage := mime.EmailLinkKeys{}
	switch {
	case errors.Is(err, sql.ErrNoRows):
		linkage.Outcome = "missing_raw"
	case err != nil:
		return linkage, fmt.Errorf("read linkage raw: %w", err)
	case format != emailLinkageRawFormat:
		linkage.Outcome = "unsupported_raw"
	case compression.Valid && compression.String != "" && compression.String != "none" && compression.String != "zlib":
		linkage.Outcome = "invalid_raw"
	default:
		raw, _, decodeErr := decodeMessageRawBounded(compressed, compression, mime.EmailLinkageMaxBytes, errEmailLinkageRawTooLarge)
		switch {
		case errors.Is(decodeErr, errEmailLinkageRawTooLarge):
			linkage.Outcome = "size_limit"
		case decodeErr != nil:
			linkage.Outcome = "invalid_raw"
		default:
			linkage = mime.ExtractEmailLinkKeys(raw)
		}
	}
	return linkage, nil
}

// RepairEmailLinkageContext derives the keys of every pending email of one
// source, a page per transaction. Committed pages stay derived, so a
// cancelled run resumes where it stopped. A source with nothing pending costs
// one indexed lookup, so every sync runs it.
//
// A change to the extraction rules that changes output must clear
// email_linkage_outcome for the affected rows, or derived rows keep the old
// answer.
func (s *Store) RepairEmailLinkageContext(
	ctx context.Context, sourceID int64, progress func(EmailLinkageRepairSummary),
) (EmailLinkageRepairSummary, error) {
	scanned, incomplete, err := s.derivePagesContext(ctx, sourceID, "derive email linkage",
		func(tx *loggedTx, after int64, limit int) ([]int64, error) {
			var ids []int64
			err := scanIDsTx(ctx, tx, func(rows *loggedRows) error {
				var id int64
				if err := rows.Scan(&id); err != nil {
					return err
				}
				ids = append(ids, id)
				return nil
			}, emailLinkagePendingPageQuery, sourceID, after, limit)
			return ids, err
		},
		func(tx *loggedTx, id int64) (bool, error) {
			if err := s.lockMeetingEvidenceWith(ctx, tx, id); err != nil {
				return false, err
			}
			// The page query selects only emails.
			return s.refreshEmailLinkageTx(ctx, tx, id, emailLinkageInput{emailChecked: true})
		},
		func(scanned, incomplete int64) {
			if progress != nil {
				progress(EmailLinkageRepairSummary{Scanned: scanned, Incomplete: incomplete})
			}
		})
	return EmailLinkageRepairSummary{Scanned: scanned, Incomplete: incomplete}, err
}
