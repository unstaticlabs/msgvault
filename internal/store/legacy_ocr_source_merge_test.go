package store_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/authz"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestLegacyOCRFollowsSourceMerge(t *testing.T) {
	ctx := t.Context()
	f := storetest.New(t)
	st := f.Store
	messageID, attachmentID, originViewerID, hash := prepareLegacyOCRSearchFixture(t, f)

	destination, err := st.GetOrCreateSource("gmail", "ocr-destination@example.test")
	require.NoError(t, err)
	destinationViewer, err := st.RecordUserLogin(ctx, store.UserLogin{
		Issuer: "https://idp.example.test", Subject: "ocr-destination-viewer",
		Email: "ocr-destination-viewer@example.test", DisplayName: "Synthetic destination viewer", Role: "viewer",
	})
	require.NoError(t, err)
	require.NoError(t, st.SetUserSources(ctx, destinationViewer.ID, []int64{destination.ID}))

	originPrincipal := authz.Principal{Kind: authz.PrincipalUser, Role: authz.RoleViewer, UserID: originViewerID, VisibleSourceIDs: []int64{f.Source.ID}}
	destinationPrincipal := authz.Principal{Kind: authz.PrincipalUser, Role: authz.RoleViewer, UserID: destinationViewer.ID, VisibleSourceIDs: []int64{destination.ID}}
	search := func(principal authz.Principal) []store.LegacyOCRSearchResult {
		t.Helper()
		response, err := st.SearchLegacyOCR(ctx, principal, store.LegacyOCRSearchRequest{Query: "école synthétique"})
		require.NoError(t, err)
		return response.Results
	}
	original := search(originPrincipal)
	require.Len(t, original, 1)
	require.Empty(t, search(destinationPrincipal))

	merge := store.MergeSourcesRequest{FromSourceID: f.Source.ID, IntoSourceID: destination.ID, DryRun: true}
	preview, err := st.MergeSourcesContext(ctx, merge)
	require.NoError(t, err)
	require.Equal(t, int64(1), preview.MessagesMoved)
	require.Equal(t, original, search(originPrincipal))
	require.Empty(t, search(destinationPrincipal))

	merge.DryRun = false
	applied, err := st.MergeSourcesContext(ctx, merge)
	require.NoError(t, err)
	require.Equal(t, int64(1), applied.MessagesMoved)
	require.Empty(t, search(originPrincipal))
	moved := search(destinationPrincipal)
	require.Len(t, moved, 1)
	require.Equal(t, destination.ID, moved[0].SourceID)
	require.Equal(t, messageID, moved[0].MessageID)
	require.Equal(t, attachmentID, moved[0].AttachmentID)
	require.Equal(t, hash, moved[0].CanonicalBlobHash)
	require.Equal(t, original[0].SourcePartKey, moved[0].SourcePartKey)
	require.Equal(t, original[0].OccurrenceKey, moved[0].OccurrenceKey)
	require.Equal(t, original[0].ExtractionID, moved[0].ExtractionID)
	require.Equal(t, original[0].Excerpt, moved[0].Excerpt)

	replay, err := st.MergeSourcesContext(ctx, merge)
	require.NoError(t, err)
	require.True(t, replay.AlreadyMerged)
	require.Equal(t, moved, search(destinationPrincipal))

	require.NoError(t, st.SetUserSources(ctx, destinationViewer.ID, nil))
	require.Empty(t, search(destinationPrincipal), "an existing session must respect withdrawal of the new source grant")
}

func TestLegacyOCRFollowsCopiedAttachmentOnSurvivingMessage(t *testing.T) {
	ctx := t.Context()
	f := storetest.New(t)
	st := f.Store
	historyID, attachmentID, viewerID, hash := prepareLegacyOCRSearchFixture(t, f)

	destination, err := st.GetOrCreateSource("gmail", "ocr-copy-destination@example.test")
	require.NoError(t, err)
	recipients := []string{"recipient@example.test"}
	require.Equal(t, historyID, emailMergeFixtureMessage(t, st, f.Source.ID, "legacy-ocr-synthetic", recipients, true))
	survivorID := emailMergeFixtureMessage(t, st, destination.ID, "surviving-message", recipients, true)
	// Native dedup keeps equal MIME payloads together but copies an alternate
	// filename to the survivor as separate historical evidence.
	require.NoError(t, st.UpsertAttachmentRecord(ctx, survivorID, store.AttachmentWrite{
		Filename: "existing.pdf", Size: 128, MIMEType: "application/pdf",
		StoragePath: hash[:2] + "/" + hash, ContentHash: hash, SourcePartKey: "mime:2.1",
		Role: store.AttachmentRoleStandalone, RoleSource: store.AttachmentRoleSourceMIMEDisposition,
	}))
	require.NoError(t, st.SetUserSources(ctx, viewerID, []int64{f.Source.ID, destination.ID}))
	principal := authz.Principal{Kind: authz.PrincipalUser, Role: authz.RoleViewer, UserID: viewerID, VisibleSourceIDs: []int64{f.Source.ID, destination.ID}}
	search := func(messageID int64) []store.LegacyOCRSearchResult {
		t.Helper()
		response, err := st.SearchLegacyOCR(ctx, principal, store.LegacyOCRSearchRequest{
			Query: "école synthétique", MessageID: messageID,
		})
		require.NoError(t, err)
		return response.Results
	}
	original := search(historyID)
	require.Len(t, original, 1)
	require.Empty(t, search(survivorID))

	merge := store.MergeSourcesRequest{FromSourceID: f.Source.ID, IntoSourceID: destination.ID}
	applied, err := st.MergeSourcesContext(ctx, merge)
	require.NoError(t, err)
	require.Equal(t, int64(1), applied.DuplicatesHidden)
	require.Empty(t, search(historyID))
	var copiedID int64
	var copiedPartKey string
	require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`
		SELECT a.id, a.source_part_key
		FROM source_merge_attachments copy JOIN attachments a ON a.id = copy.attachment_id
		WHERE copy.original_attachment_id = ? AND a.message_id = ?
	`), attachmentID, survivorID).Scan(&copiedID, &copiedPartKey))
	require.NotEqual(t, attachmentID, copiedID)
	require.NotEqual(t, original[0].SourcePartKey, copiedPartKey)

	moved := search(survivorID)
	require.Len(t, moved, 1)
	require.Equal(t, destination.ID, moved[0].SourceID)
	require.Equal(t, survivorID, moved[0].MessageID)
	require.Equal(t, copiedID, moved[0].AttachmentID)
	require.Equal(t, copiedPartKey, moved[0].SourcePartKey)
	require.Equal(t, hash, moved[0].CanonicalBlobHash)
	require.Equal(t, original[0].OccurrenceKey, moved[0].OccurrenceKey)
	require.Equal(t, original[0].ExtractionID, moved[0].ExtractionID)
	require.Equal(t, original[0].Excerpt, moved[0].Excerpt)

	replay, err := st.MergeSourcesContext(ctx, merge)
	require.NoError(t, err)
	require.True(t, replay.AlreadyMerged)
	require.Equal(t, moved, search(survivorID))

	retired, err := st.RetireLegacyOCRProfile(ctx, "profile")
	require.NoError(t, err)
	require.True(t, retired)
	require.Empty(t, search(survivorID))
}
