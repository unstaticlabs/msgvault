package store_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

// TestAcceptedMatchIsWithdrawnWhenAnIdentityLeavesTheScope covers a source that
// starts to mention a participant between the decision and its application.
func TestAcceptedMatchIsWithdrawnWhenAnIdentityLeavesTheScope(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := storetest.New(t).Store
	ctx := t.Context()
	source := func(name string) (int64, int64) {
		source, err := st.GetOrCreateSource("gmail", name+"@example.test")
		require.NoError(err)
		conversation, err := st.EnsureConversation(ctx, source.ID, name, "Synthetic")
		require.NoError(err)
		message, err := st.UpsertMessageContext(ctx, &store.Message{
			SourceID: source.ID, ConversationID: conversation, SourceMessageID: name, MessageType: "email",
		})
		require.NoError(err)
		return source.ID, message
	}
	own, message := source("own")
	_, elsewhere := source("elsewhere")
	participant := func(name string) int64 {
		id, err := st.EnsureParticipant(name+"@example.test", name, "example.test")
		require.NoError(err)
		return id
	}
	left, right := participant("left"), participant("right")
	require.NoError(st.ReplaceMessageRecipients(message, "to", []int64{left, right}, []string{"left", "right"}))
	candidate, _, err := st.UpsertIdentityMatchCandidateContext(ctx, store.IdentityMatchCandidateInput{
		LeftKind: store.IdentityMatchParticipant, LeftID: left, RightKind: store.IdentityMatchParticipant, RightID: right,
		Basis: store.IdentityMatchEmail, State: store.IdentityMatchStateCandidate, Source: store.ProvenanceArchiveObservation,
	})
	require.NoError(err)
	_, err = st.DB().ExecContext(ctx, st.Rebind(
		`INSERT INTO identity_match_candidate_sources (candidate_id, source_id) VALUES (?, ?)`), candidate.ID, own)
	require.NoError(err)
	review, err := st.GetIdentityMatchReviewContext(ctx, candidate.ID)
	require.NoError(err)

	t.Cleanup(st.SetIdentityMatchReviewAfterDecisionHookForTest(func() {
		require.NoError(st.ReplaceMessageRecipients(elsewhere, "to", []int64{right}, []string{"right"}))
	}))
	_, _, err = st.DecideIdentityMatchReviewedContext(
		sourcescope.WithSourceIDs(ctx, []int64{own}), candidate.ID, review.ReviewToken, store.IdentityMatchStateAccepted, nil)
	require.ErrorIs(err, store.ErrIdentityMatchNotFound)

	current, err := st.GetIdentityMatchCandidateContext(ctx, candidate.ID)
	require.NoError(err)
	assert.Equal(store.IdentityMatchStateConflict, current.State)
	applied, err := st.ApplyAcceptedIdentityMatchesContext(ctx, 10)
	require.NoError(err)
	assert.Zero(applied)
	members, err := st.ClusterMembers(left)
	require.NoError(err)
	assert.Equal([]int64{left}, members)
}
