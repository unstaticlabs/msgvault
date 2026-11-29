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
