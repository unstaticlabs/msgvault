package cmd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/authz"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestLegacyDocumentsCommandsRetireAndPurgeOnlyLocalDerivatives(t *testing.T) {
	t.Setenv(daemonCLISubprocessEnv, strconv.Itoa(os.Getppid()))
	ctx := t.Context()
	f := storetest.New(t)
	archive := f.Store
	originals := t.TempDir()
	execSQL := func(query string, args ...any) {
		t.Helper()
		_, err := archive.DB().ExecContext(ctx, archive.Rebind(query), args...)
		require.NoError(t, err)
	}
	for _, profile := range []string{"archive-a", "archive-b"} {
		execSQL(`INSERT INTO usl_legacy_ocr_consents(profile_id,profile_fingerprint,retention_posture,training_posture,consented_at)
			VALUES (?,?,'standard','opted-out','2025-01-01')`, profile, profile+"-fingerprint")
	}
	type example struct {
		name, profile, hash, path string
		messageID, attachmentID   int64
	}
	examples := []example{{name: "first", profile: "archive-a"}, {name: "second", profile: "archive-b"}, {name: "third", profile: "archive-a"}}
	for i := range examples {
		sample := &examples[i]
		payload := []byte("synthetic original " + sample.name)
		digest := sha256.Sum256(payload)
		sample.hash = hex.EncodeToString(digest[:])
		relative := filepath.Join(sample.hash[:2], sample.hash)
		sample.path = filepath.Join(originals, relative)
		require.NoError(t, os.MkdirAll(filepath.Dir(sample.path), 0700))
		require.NoError(t, os.WriteFile(sample.path, payload, 0600))
		sample.messageID = f.CreateMessage("archived-ocr-" + sample.name)
		require.NoError(t, archive.UpsertAttachmentRecord(ctx, sample.messageID, store.AttachmentWrite{
			Filename: sample.name + ".pdf", SourcePartKey: "mime:1.2", MIMEType: "application/pdf",
			Role: store.AttachmentRoleStandalone, RoleSource: store.AttachmentRoleSourceMIMEDisposition,
			ContentHash: sample.hash, StoragePath: relative, Size: int64(len(payload)),
		}))
		require.NoError(t, archive.DB().QueryRowContext(ctx, archive.Rebind(`SELECT id FROM attachments WHERE message_id=?`), sample.messageID).Scan(&sample.attachmentID))
		execSQL(`INSERT INTO usl_legacy_ocr_occurrences(occurrence_key,extraction_id,attachment_id,message_id,source_id,
			source_part_key,canonical_blob_hash,attachment_role,role_source,profile_id,profile_fingerprint,provider,model)
			VALUES (?,?,?,?,?,'mime:1.2',?,'standalone','mime_disposition',?,?,'synthetic','test-model')`,
			sample.name, sample.name, sample.attachmentID, sample.messageID, f.Source.ID, sample.hash, sample.profile, sample.profile+"-fingerprint")
		execSQL(`INSERT INTO usl_legacy_ocr_chunks(extraction_id,chunk_key,ordinal,text,checksum,heading_path,first_unit_index,last_unit_index,truncated)
			VALUES (?,'chunk',0,?,'checksum','[]',0,0,FALSE)`, sample.name, "archived synthetic text "+sample.name)
	}

	opened := 0
	run := func(args ...string) (string, error) {
		t.Helper()
		cmd := newLegacyDocumentsCmd(func(context.Context) (*store.Store, func(), error) {
			opened++
			return archive, func() {}, nil
		})
		var stdout bytes.Buffer
		cmd.SetOut(&stdout)
		cmd.SetErr(&stdout)
		cmd.SilenceErrors = true
		cmd.SilenceUsage = true
		cmd.SetArgs(args)
		err := cmd.ExecuteContext(ctx)
		return stdout.String(), err
	}
	search := func(expected int) {
		t.Helper()
		response, err := archive.SearchLegacyOCR(ctx, authz.Loopback(), store.LegacyOCRSearchRequest{Query: "synthetic text"})
		require.NoError(t, err)
		require.Len(t, response.Results, expected)
	}
	count := func(query string, expected int, args ...any) {
		t.Helper()
		var observed int
		require.NoError(t, archive.DB().QueryRowContext(ctx, archive.Rebind(query), args...).Scan(&observed))
		require.Equal(t, expected, observed)
	}
	first, second, third := examples[0], examples[1], examples[2]
	search(3)
	_, err := run("retire", first.profile)
	require.ErrorContains(t, err, "requires --yes")
	_, err = run("purge-derived", "--hash", first.hash)
	require.ErrorContains(t, err, "requires --yes")
	require.Zero(t, opened)
	search(3)

	message, err := run("retire", first.profile, "--yes")
	require.NoError(t, err)
	require.Contains(t, message, "Retired document extraction profile "+first.profile)
	search(1)
	count(`SELECT COUNT(*) FROM usl_legacy_ocr_chunks`, 3)
	_, err = run("retire", first.profile, "--yes")
	require.ErrorContains(t, err, "not found or is already retired")
	_, err = run("retire", "unknown-profile", "--yes")
	require.ErrorContains(t, err, "not found or is already retired")

	_, err = run("purge-derived", "--hash", strings.ToUpper(first.hash), "--yes")
	require.ErrorContains(t, err, "exact lowercase SHA-256")
	count(`SELECT COUNT(*) FROM usl_legacy_ocr_chunks`, 3)
	message, err = run("purge-derived", "--hash", first.hash, "--yes")
	require.NoError(t, err)
	require.Contains(t, message, "Purged 1 extraction(s) and 1 current head(s)")
	count(`SELECT COUNT(*) FROM usl_legacy_ocr_chunks WHERE extraction_id=?`, 0, first.name)
	count(`SELECT COUNT(*) FROM usl_legacy_ocr_chunks WHERE extraction_id IN (?,?)`, 2, second.name, third.name)
	message, err = run("purge-derived", "--hash", first.hash, "--yes")
	require.NoError(t, err)
	require.Contains(t, message, "Purged 0 extraction(s) and 0 current head(s)")
	search(1)
	for _, sample := range examples {
		current, err := os.ReadFile(sample.path)
		require.NoError(t, err)
		require.Equal(t, "synthetic original "+sample.name, string(current))
		count(`SELECT COUNT(*) FROM attachments WHERE id=? AND message_id=? AND content_hash=?`, 1, sample.attachmentID, sample.messageID, sample.hash)
	}
}
