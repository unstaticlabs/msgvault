package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
)

// SchemaVersion identifies a completed InitSchemaContext. Increment it for any
// main archive schema change, including indexes, or required data migration.
// Runtime-only consumers require an exact match and never run migrations.
// TestSchemaVersionContract catches most missed bumps. API, cache and optional
// vector backend versions are independent.
const SchemaVersion = 43

const (
	previousForkSchemaVersion = 32
	forkArchiveLayoutKey      = "usl_archive_layout"
	forkArchiveLayout         = "msgvault-v0.24-1"
)

// SchemaVersionContext reads the stored completion marker without migrating.
// A missing marker identifies a legacy archive and returns zero.
func (s *Store) SchemaVersionContext(ctx context.Context) (int, error) {
	var exists bool
	query := "SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'archive_metadata')"
	if s.IsPostgreSQL() {
		query = "SELECT to_regclass('archive_metadata') IS NOT NULL"
	}
	if err := s.db.QueryRowContext(ctx, query).Scan(&exists); err != nil {
		return 0, err
	}
	if !exists {
		return 0, nil
	}
	var value string
	err := s.db.QueryRowContext(ctx, "SELECT value FROM archive_metadata WHERE key = 'schema_version'").Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	version, err := strconv.Atoi(value)
	if err != nil || version <= 0 {
		return 0, fmt.Errorf("invalid archive schema version %q", value)
	}
	return version, nil
}

// ValidateSchemaContext performs read-only readiness checks. Only setup runs
// InitSchemaContext; callers with a runtime role must never try to repair here.
func (s *Store) ValidateSchemaContext(ctx context.Context) error {
	version, err := s.SchemaVersionContext(ctx)
	if err != nil {
		return err
	}
	if version != SchemaVersion {
		return fmt.Errorf("archive schema version %d does not match %d; run setup with the matching release", version, SchemaVersion)
	}
	return s.validateCompletedForkSchema(ctx)
}

// InitSchemaUnlessCurrentContext prepares an archive for writes. Current
// PostgreSQL archives validate identity, repair account identity keys, and
// reconcile system seeds and the default collection without schema DDL.
// Concurrent index retries wait for the full initializer on upgrade,
// msgvault migrate, or setup. Other archives run the full initializer.
func (s *Store) InitSchemaUnlessCurrentContext(ctx context.Context) error {
	if s.IsPostgreSQL() {
		version, err := s.SchemaVersionContext(ctx)
		if err != nil {
			return err
		}
		if version == SchemaVersion {
			if err := s.validateCompletedForkSchema(ctx); err != nil {
				return err
			}
			if err := s.ensureAccountIdentityAddressKeys(ctx); err != nil {
				return err
			}
			if err := s.EnsureSeededAttributeDefinitionsContext(ctx); err != nil {
				return fmt.Errorf("ensure seeded attribute definitions: %w", err)
			}
			if err := s.EnsureSeededRelationshipTypesContext(ctx); err != nil {
				return err
			}
			return s.EnsureDefaultCollectionContext(ctx)
		}
	}
	return s.InitSchemaContext(ctx)
}

func (s *Store) validateArchiveUIDContext(ctx context.Context) error {
	uid, err := s.ArchiveUIDContext(ctx)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && uid == "") {
		return fmt.Errorf("%w: archive UID is missing", ErrArchiveIdentityCorrupt)
	}
	return err
}

func (s *Store) validateCompletedForkSchema(ctx context.Context) error {
	if err := s.validateCompletedForkLayout(ctx); err != nil {
		return err
	}
	return s.validateArchiveUIDContext(ctx)
}

// An upstream version number says nothing about this fork's source authority.
func (s *Store) validateCompletedForkLayout(ctx context.Context) error {
	var actual string
	if err := s.db.QueryRowContext(ctx, `SELECT value FROM archive_metadata WHERE key=?`, forkArchiveLayoutKey).Scan(&actual); err != nil {
		return fmt.Errorf("read fork archive layout: %w", err)
	}
	if actual != forkArchiveLayout {
		return fmt.Errorf("incompatible fork archive layout %q", actual)
	}
	if err := s.validateForkAuthorityTables(ctx); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `SELECT attachment_id, source_id, message_id, canonical_blob_hash
		FROM usl_legacy_ocr_occurrences WHERE FALSE`); err != nil {
		return fmt.Errorf("validate archived OCR occurrence layout: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `SELECT extraction_id, chunk_key, text FROM usl_legacy_ocr_chunks WHERE FALSE`); err != nil {
		return fmt.Errorf("validate archived OCR chunk layout: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `SELECT profile_id, profile_fingerprint, consented_at, revoked_at
		FROM usl_legacy_ocr_consents WHERE FALSE`); err != nil {
		return fmt.Errorf("validate archived OCR consent layout: %w", err)
	}
	cleanupTrigger := `SELECT EXISTS (SELECT 1 FROM sqlite_schema WHERE type='trigger'
		AND tbl_name='usl_legacy_ocr_occurrences' AND name='trg_usl_prune_unowned_ocr')`
	if s.IsPostgreSQL() {
		cleanupTrigger = `SELECT EXISTS (SELECT 1 FROM pg_trigger
			WHERE tgrelid='usl_legacy_ocr_occurrences'::regclass AND tgname='trg_usl_prune_unowned_ocr'
			AND tgenabled IN ('O','A'))`
	}
	var cleanupAvailable bool
	if err := s.db.QueryRowContext(ctx, cleanupTrigger).Scan(&cleanupAvailable); err != nil {
		return fmt.Errorf("validate archived OCR cleanup: %w", err)
	}
	if !cleanupAvailable {
		return errors.New("archived OCR cleanup trigger is missing or disabled")
	}
	return nil
}

func (s *Store) validateForkAuthorityTables(ctx context.Context) error {
	// These queries resolve the authority-bearing columns without scanning rows.
	for _, query := range []string{
		`SELECT id, email, role, disabled FROM users WHERE FALSE`,
		`SELECT user_id, issuer, subject FROM user_identities WHERE FALSE`,
		`SELECT user_id, source_id FROM user_sources WHERE FALSE`,
		`SELECT uid, anchor_message_id, live_message_id FROM email_work_seeds WHERE FALSE`,
		`SELECT uid, revision, active, actor_user_id FROM email_work_actions WHERE FALSE`,
		`SELECT action_uid, seed_uid FROM email_work_action_targets WHERE FALSE`,
	} {
		if _, err := s.db.ExecContext(ctx, query); err != nil {
			return fmt.Errorf("validate fork source grants and Inbox authority layout: %w", err)
		}
	}
	return nil
}
