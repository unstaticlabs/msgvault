package store_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/authz"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestLegacyOCRSearchKeepsLiveAuthority(t *testing.T) {
	for _, tc := range []struct{ name, mutate string }{
		{"visible", ""},
		{"last source revoked", `DELETE FROM user_sources`},
		{"disabled reader", `UPDATE users SET disabled=TRUE`},
		{"current part replaced", `UPDATE attachments SET source_part_key='mime:1.3'`},
		{"current bytes replaced", `UPDATE attachments SET content_hash='eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee'`},
		{"current role invalidated", `UPDATE attachments SET attachment_role='inline'`},
		{"message removed at source", `UPDATE messages SET deleted_from_source_at=CURRENT_TIMESTAMP`},
		{"profile authority revoked", `UPDATE usl_legacy_ocr_consents SET revoked_at='2026-01-01'`},
		{"profile authority missing", `DELETE FROM usl_legacy_ocr_consents`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := storetest.New(t)
			st := f.Store
			messageID, attachmentID, viewerID, hash := prepareLegacyOCRSearchFixture(t, f)
			principal := authz.Principal{Kind: authz.PrincipalUser, Role: authz.RoleViewer, UserID: viewerID, VisibleSourceIDs: []int64{f.Source.ID}}
			if tc.mutate != "" {
				_, err := st.DB().ExecContext(ctx, tc.mutate)
				require.NoError(t, err)
			}
			response, err := st.SearchLegacyOCR(ctx, principal, store.LegacyOCRSearchRequest{Query: "école synthétique"})
			require.NoError(t, err)
			if tc.mutate != "" {
				require.Empty(t, response.Results)
				byFilename, err := st.SearchLegacyOCR(ctx, principal, store.LegacyOCRSearchRequest{Query: "synthetic.pdf"})
				require.NoError(t, err)
				assert.Empty(t, byFilename.Results)
				return
			}
			require.Len(t, response.Results, 1)
			got := response.Results[0]
			require.Equal(t, "Un extrait ÉCOLE synthétique", got.Excerpt)
			require.Equal(t, "ÉCOLE", string([]rune(got.Excerpt)[got.HighlightStart:got.HighlightEnd]))
			require.Equal(t, f.Source.ID, got.SourceID)
			require.Equal(t, messageID, got.MessageID)
			require.Equal(t, attachmentID, got.AttachmentID)
			require.Equal(t, "mime:1.2", got.SourcePartKey)
			require.Equal(t, "test-model", got.Model)
			require.Equal(t, hash, got.CanonicalBlobHash)
			response, err = st.SearchLegacyOCR(ctx, principal, store.LegacyOCRSearchRequest{Query: "école", SourceIDs: []int64{f.Source.ID + 1}})
			require.NoError(t, err)
			require.Empty(t, response.Results)
			principal.VisibleSourceIDs = []int64{}
			response, err = st.SearchLegacyOCR(ctx, principal, store.LegacyOCRSearchRequest{Query: "école"})
			require.NoError(t, err)
			require.Empty(t, response.Results)
		})
	}
}

func TestLegacyOCRSearchDateBoundsCompareInstants(t *testing.T) {
	ctx := t.Context()
	fixture := storetest.New(t)
	st := fixture.Store
	messageID, _, viewerID, _ := prepareLegacyOCRSearchFixture(t, fixture)
	_, err := st.DB().ExecContext(ctx, st.Rebind(`UPDATE messages SET sent_at='2024-01-15 10:00:00-05:00' WHERE id=?`), messageID)
	require.NoError(t, err)
	principal := authz.Principal{Kind: authz.PrincipalUser, Role: authz.RoleViewer, UserID: viewerID, VisibleSourceIDs: []int64{fixture.Source.ID}}

	bound := func(value string) *time.Time {
		t.Helper()
		if value == "" {
			return nil
		}
		instant, err := time.Parse(time.RFC3339, value)
		require.NoError(t, err)
		return &instant
	}
	for _, test := range []struct {
		name, after, before string
		included            bool
	}{
		{"UTC window includes the stored instant", "2024-01-15T14:00:00Z", "2024-01-15T16:00:00Z", true},
		{"equivalent offset window includes the stored instant", "2024-01-15T20:00:00+06:00", "2024-01-15T22:00:00+06:00", true},
		{"UTC lower bound is inclusive", "2024-01-15T15:00:00Z", "", true},
		{"offset lower bound is inclusive", "2024-01-15T21:00:00+06:00", "", true},
		{"later lower bound excludes the stored instant", "2024-01-15T15:00:01Z", "", false},
		{"UTC upper bound is exclusive", "", "2024-01-15T15:00:00Z", false},
		{"offset upper bound is exclusive", "", "2024-01-15T21:00:00+06:00", false},
	} {
		after, before := bound(test.after), bound(test.before)
		t.Run(test.name, func(t *testing.T) {
			response, err := st.SearchLegacyOCR(t.Context(), principal, store.LegacyOCRSearchRequest{
				Query:  "école",
				After:  after,
				Before: before,
			})
			require.NoError(t, err)
			if !test.included {
				require.Empty(t, response.Results)
				return
			}
			require.Len(t, response.Results, 1)
			require.Equal(t, messageID, response.Results[0].MessageID)
		})
	}
}

func TestLegacyOCRSearchMatchesLiveFilenameAndReportsWhy(t *testing.T) {
	ctx := t.Context()
	f := storetest.New(t)
	st := f.Store
	_, attachmentID, viewerID, _ := prepareLegacyOCRSearchFixture(t, f)
	principal := authz.Principal{Kind: authz.PrincipalUser, Role: authz.RoleViewer, UserID: viewerID, VisibleSourceIDs: []int64{f.Source.ID}}
	_, err := st.DB().ExecContext(ctx, st.Rebind("UPDATE attachments SET filename=? WHERE id=?"), "RÉSUMÉ_100% second.pdf", attachmentID)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(ctx, `INSERT INTO usl_legacy_ocr_chunks
		(extraction_id,chunk_key,ordinal,text,checksum,heading_path,first_unit_index,last_unit_index,truncated)
		VALUES ('extraction','later-chunk',1,'Le SECOND paragraphe','second-checksum','[]',1,1,FALSE)`)
	require.NoError(t, err)

	for _, tc := range []struct {
		name      string
		query     string
		signals   []string
		excerpt   string
		highlight string
	}{
		{"filename only", "résumé_100% SECOND", []string{"filename"}, "Un extrait ÉCOLE synthétique", ""},
		{"content only", "école extrait", []string{"content"}, "Un extrait ÉCOLE synthétique", "ÉCOLE"},
		{"match both signals", "second", []string{"content", "filename"}, "Le SECOND paragraphe", "SECOND"},
		{"stale filename", "synthetic.pdf", nil, "", ""},
		{"terms split across fields", "résumé école", nil, "", ""},
		{"literal wildcard", "résumé%", nil, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := st.SearchLegacyOCR(t.Context(), principal, store.LegacyOCRSearchRequest{Query: tc.query})
			require.NoError(t, err)
			if tc.signals == nil {
				assert.Empty(t, resp.Results)
				return
			}
			require.Len(t, resp.Results, 1)
			got := resp.Results[0]
			assert.Equal(t, attachmentID, got.AttachmentID)
			assert.Equal(t, "RÉSUMÉ_100% second.pdf", got.Filename)
			assert.Equal(t, tc.signals, got.MatchedSignals)
			assert.Equal(t, tc.excerpt, got.Excerpt)
			require.GreaterOrEqual(t, got.HighlightStart, 0)
			require.GreaterOrEqual(t, got.HighlightEnd, got.HighlightStart)
			require.LessOrEqual(t, got.HighlightEnd, len([]rune(got.Excerpt)))
			assert.Equal(t, tc.highlight, string([]rune(got.Excerpt)[got.HighlightStart:got.HighlightEnd]))
		})
	}
}

func prepareLegacyOCRSearchFixture(t *testing.T, f *storetest.Fixture) (int64, int64, int64, string) {
	t.Helper()
	ctx := t.Context()
	st := f.Store
	messageID := f.CreateMessage("legacy-ocr-synthetic")
	hash := strings.Repeat("b", 64)
	require.NoError(t, st.UpsertAttachmentRecord(ctx, messageID, store.AttachmentWrite{
		Filename: "synthetic.pdf", Size: 128, MIMEType: "application/pdf",
		StoragePath: hash[:2] + "/" + hash, ContentHash: hash, SourcePartKey: "mime:1.2",
		Role: store.AttachmentRoleStandalone, RoleSource: store.AttachmentRoleSourceMIMEDisposition,
	}))
	var attachmentID, viewerID int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT id FROM attachments WHERE message_id=?`), messageID).Scan(&attachmentID))
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `INSERT INTO users(email,role) VALUES ('ocr-viewer@example.test','viewer') RETURNING id`).Scan(&viewerID))
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := st.DB().ExecContext(ctx, st.Rebind(query), args...)
		require.NoError(t, err)
	}
	exec(`INSERT INTO user_sources(user_id,source_id) VALUES (?,?)`, viewerID, f.Source.ID)
	exec(`INSERT INTO usl_legacy_ocr_consents(profile_id,profile_fingerprint,retention_posture,training_posture,consented_at)
		VALUES ('profile','fingerprint','standard','opted-out','2025-01-01')`)
	exec(`INSERT INTO usl_legacy_ocr_occurrences (occurrence_key,extraction_id,attachment_id,message_id,source_id,source_part_key,
		canonical_blob_hash,attachment_role,role_source,profile_id,profile_fingerprint,provider,model)
		VALUES ('occurrence','extraction',?,?,?,'mime:1.2',?,'standalone','mime_disposition','profile','fingerprint','synthetic','test-model')`,
		attachmentID, messageID, f.Source.ID, hash)
	exec(`INSERT INTO usl_legacy_ocr_chunks(extraction_id,chunk_key,ordinal,text,checksum,heading_path,first_unit_index,last_unit_index,truncated)
		VALUES ('extraction','chunk',0,'Un extrait ÉCOLE synthétique','checksum','[]',0,0,FALSE)`)
	return messageID, attachmentID, viewerID, hash
}

func TestLegacyOCRPrunesTextOnlyAfterPermanentRemoval(t *testing.T) {
	for _, scenario := range []string{"attachment purge", "source purge", "logical deletion then GC", "shared extraction"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			f := storetest.New(t)
			st := f.Store
			messageID, _, _, hash := prepareLegacyOCRSearchFixture(t, f)
			countRows := func(table string, want int) {
				t.Helper()
				var count int
				require.NoError(t, st.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&count))
				require.Equal(t, want, count)
			}
			countRows("usl_legacy_ocr_chunks", 1)
			switch scenario {
			case "attachment purge":
				require.NoError(t, st.DeleteKeyedAttachmentsExceptContext(ctx, messageID, "mime:", ""))
			case "source purge":
				_, _, err := st.RemoveSourceSerialized(ctx, f.Source.ID)
				require.NoError(t, err)
			case "logical deletion then GC":
				if st.IsPostgreSQL() {
					t.Skip("native archive GC is SQLite-only")
				}
				_, err := st.DB().ExecContext(ctx, st.Rebind(`UPDATE messages SET deleted_from_source_at=CURRENT_TIMESTAMP WHERE id=?`), messageID)
				require.NoError(t, err)
				countRows("usl_legacy_ocr_chunks", 1)
				plan, err := st.PlanGCContext(ctx)
				require.NoError(t, err)
				require.Equal(t, int64(1), plan.SourceDeleted)
				deleted, err := st.ExecuteGCContext(ctx, plan)
				require.NoError(t, err)
				require.Equal(t, int64(1), deleted)
			case "shared extraction":
				otherSource, err := st.GetOrCreateSource("gmail", "ocr-shared-source@example.test")
				require.NoError(t, err)
				convID, err := st.EnsureConversation(ctx, otherSource.ID, "ocr-shared", "Shared synthetic attachment")
				require.NoError(t, err)
				otherMessage := (&storetest.Fixture{T: t, Store: st, Source: otherSource, ConvID: convID}).CreateMessage("ocr-shared")
				require.NoError(t, st.UpsertAttachmentRecord(ctx, otherMessage, store.AttachmentWrite{
					Filename: "other.pdf", MIMEType: "application/pdf", SourcePartKey: "mime:1.2",
					StoragePath: hash[:2] + "/" + hash, ContentHash: hash,
					Role: store.AttachmentRoleStandalone, RoleSource: store.AttachmentRoleSourceMIMEDisposition,
				}))
				_, err = st.DB().ExecContext(ctx, st.Rebind(`INSERT INTO usl_legacy_ocr_occurrences (
					occurrence_key,extraction_id,attachment_id,message_id,source_id,source_part_key,canonical_blob_hash,
					attachment_role,role_source,profile_id,profile_fingerprint,provider,model)
					SELECT 'other','extraction',id,message_id,?,source_part_key,content_hash,
						attachment_role,role_source,'profile','fingerprint','synthetic','test-model'
					FROM attachments WHERE message_id=?`), otherSource.ID, otherMessage)
				require.NoError(t, err)
				countRows("usl_legacy_ocr_occurrences", 2)
				_, _, err = st.RemoveSourceSerialized(ctx, f.Source.ID)
				require.NoError(t, err)
				countRows("usl_legacy_ocr_occurrences", 1)
				countRows("usl_legacy_ocr_chunks", 1)
				require.NoError(t, st.DeleteKeyedAttachmentsExceptContext(ctx, otherMessage, "mime:", ""))
			}
			countRows("usl_legacy_ocr_occurrences", 0)
			countRows("usl_legacy_ocr_chunks", 0)
		})
	}
}
