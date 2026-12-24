package store_test

import (
	"context"
	"fmt"
	"testing"
	"time"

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

// scopedPeople is an archive with two sources and one message in each.
type scopedPeople struct {
	st             *store.Store
	own, other     int64
	ownMessage     int64
	otherMessage   int64
	otherChat      int64
	visibleRequest context.Context
}

func newScopedPeople(t *testing.T) scopedPeople {
	t.Helper()
	require := require.New(t)
	f := scopedPeople{st: storetest.New(t).Store}
	message := func(name string) (int64, int64, int64) {
		source, err := f.st.GetOrCreateSource("gmail", name+"@example.test")
		require.NoError(err)
		conversation, err := f.st.EnsureConversation(t.Context(), source.ID, name, "Synthetic")
		require.NoError(err)
		id, err := f.st.UpsertMessageContext(t.Context(), &store.Message{
			SourceID: source.ID, ConversationID: conversation, SourceMessageID: name, MessageType: "email",
		})
		require.NoError(err)
		return source.ID, conversation, id
	}
	f.own, _, f.ownMessage = message("own")
	f.other, f.otherChat, f.otherMessage = message("other")
	f.visibleRequest = sourcescope.WithSourceIDs(t.Context(), []int64{f.own})
	return f
}

// participant adds a participant that the given message mentions, if any.
func (f scopedPeople) participant(t *testing.T, name string, message int64) int64 {
	t.Helper()
	id, err := f.st.EnsureParticipant(name+"@example.test", name, "example.test")
	require.NoError(t, err)
	if message > 0 {
		require.NoError(t, f.st.ReplaceMessageRecipients(message, "x-"+name, []int64{id}, []string{name}))
	}
	return id
}

func (f scopedPeople) person(t *testing.T, participant int64) int64 {
	t.Helper()
	person, _, err := f.st.CreatePersonFromParticipantContext(t.Context(), participant)
	require.NoError(t, err)
	return person.ID
}

func (f scopedPeople) sees(t *testing.T, record store.ScopedRecord, id int64) bool {
	t.Helper()
	visible, err := f.st.VisibleRecordsContext(f.visibleRequest, record, []int64{id})
	require.NoError(t, err)
	return visible[id]
}

// TestEveryKindOfEvidenceCountsForAPerson adds one trace of another source at a
// time to a person that the request reads in full.
func TestEveryKindOfEvidenceCountsForAPerson(t *testing.T) {
	bind := func(t *testing.T, f scopedPeople, person, participant int64) {
		t.Helper()
		_, err := f.st.DB().ExecContext(t.Context(), f.st.Rebind(
			`INSERT INTO person_participants (person_id, participant_id) VALUES (?, ?)`), person, participant)
		require.NoError(t, err)
	}
	for name, trace := range map[string]struct {
		add func(t *testing.T, f scopedPeople, participant, person int64)
	}{
		"recipient": {add: func(t *testing.T, f scopedPeople, participant, _ int64) {
			t.Helper()
			require.NoError(t, f.st.ReplaceMessageRecipients(f.otherMessage, "to", []int64{participant}, []string{""}))
		}},
		"sender": {add: func(t *testing.T, f scopedPeople, participant, _ int64) {
			t.Helper()
			_, err := f.st.DB().ExecContext(t.Context(), f.st.Rebind(`UPDATE messages SET sender_id = ? WHERE id = ?`), participant, f.otherMessage)
			require.NoError(t, err)
		}},
		"reaction": {add: func(t *testing.T, f scopedPeople, participant, _ int64) {
			t.Helper()
			require.NoError(t, f.st.UpsertReaction(t.Context(), f.otherMessage, participant, "emoji", "x", time.Unix(1, 0).UTC()))
		}},
		"conversation member": {add: func(t *testing.T, f scopedPeople, participant, _ int64) {
			t.Helper()
			require.NoError(t, f.st.EnsureConversationParticipant(f.otherChat, participant, "member"))
		}},
		"contact observation": {add: func(t *testing.T, f scopedPeople, participant, _ int64) {
			t.Helper()
			_, err := f.st.RecordContactObservationContext(t.Context(), participant, store.ParticipantContactObservationInput{
				SourceID: &f.other, AddressKind: store.ContactAddressDisplayName, OriginalValue: "Synthetic",
				Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation},
			})
			require.NoError(t, err)
		}},
		"sweep journal": {add: func(t *testing.T, f scopedPeople, _, person int64) {
			t.Helper()
			_, err := f.st.DB().ExecContext(t.Context(), f.st.Rebind(`INSERT INTO person_sweep_changes
				(sequence, person_id, source_lane, change_kind, source_id, recorded_at)
				VALUES (900001, ?, 'conversation_text', 'upsert', ?, '2026-01-01T00:00:00Z')`), person, f.other)
			require.NoError(t, err)
		}},
		"second participant of the person": {add: func(t *testing.T, f scopedPeople, _, person int64) {
			t.Helper()
			bind(t, f, person, f.participant(t, "second", f.otherMessage))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newScopedPeople(t)
			participant := f.participant(t, "subject", f.ownMessage)
			person := f.person(t, participant)
			require.True(t, f.sees(t, store.ScopedPerson, person))
			require.True(t, f.sees(t, store.ScopedIdentity, participant))
			trace.add(t, f, participant, person)
			assert.False(t, f.sees(t, store.ScopedPerson, person))
			assert.False(t, f.sees(t, store.ScopedIdentity, participant), "the identity includes its person")
			assert.True(t, f.sees(t, store.ScopedParticipant, participant), "its own source still mentions the participant")
		})
	}
}

func TestIdentityIncludesThePersonOfALinkedParticipant(t *testing.T) {
	f := newScopedPeople(t)
	subject, linked := f.participant(t, "subject", f.ownMessage), f.participant(t, "linked", f.ownMessage)
	_, err := f.st.LinkParticipants(subject, linked)
	require.NoError(t, err)
	person := f.person(t, linked)
	require.True(t, f.sees(t, store.ScopedIdentity, subject))
	_, err = f.st.DB().ExecContext(t.Context(), f.st.Rebind(
		`INSERT INTO person_participants (person_id, participant_id) VALUES (?, ?)`), person, f.participant(t, "second", f.otherMessage))
	require.NoError(t, err)
	assert.False(t, f.sees(t, store.ScopedIdentity, subject))
}

// TestDirectorySearchReadsVisibleOrganizationsOnly compares the pages of a
// limited request with an archive that never had the other organization.
func TestDirectorySearchReadsVisibleOrganizationsOnly(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	f := newScopedPeople(t)
	ctx := t.Context()
	employ := func(person, organization int64) {
		_, err := f.st.AddEmploymentContext(ctx, store.EmploymentInput{
			PersonID: person, OrganizationID: organization, IsCurrent: new(true), Source: store.ProvenanceUser,
		})
		require.NoError(err)
	}
	organization := func(name string) int64 {
		created, err := f.st.CreateOrganizationContext(ctx, store.OrganizationInput{Name: name})
		require.NoError(err)
		return created.ID
	}
	named := func(name, address string, message int64) int64 {
		person, _, err := f.st.CreatePersonFromParticipantWithDisplayNameContext(ctx, f.participant(t, address, message), new(name))
		require.NoError(err)
		return person.ID
	}
	first, second, third := named("Alder Prefixed", "a", f.ownMessage), named("Birch Prefix", "b", f.ownMessage), named("Cedar Prefixes", "c", f.ownMessage)
	stranger := named("Stranger", "d", f.otherMessage)
	shared, separate := organization("Prefix Works"), organization("Orchard")
	employ(third, shared)
	employ(stranger, shared)
	employ(first, separate)

	search := func(ctx context.Context, text string, limit int) []int64 {
		var found []int64
		cursor := ""
		for {
			page, err := f.st.DirectoryPeoplePageContext(ctx, store.DirectoryPeopleQuery{Query: text, Limit: limit, Cursor: cursor})
			require.NoError(err)
			for _, person := range page.People {
				found = append(found, person.ID)
			}
			if page.NextCursor == "" {
				return found
			}
			cursor = page.NextCursor
		}
	}
	assert.Equal([]int64{third, stranger}, search(ctx, "works", 10))
	assert.Empty(search(f.visibleRequest, "works", 10))
	assert.Equal([]int64{first}, search(f.visibleRequest, "orchard", 10))
	assert.Equal(third, search(ctx, "prefix", 10)[1], "the organization ranks this person as an exact match")
	for _, limit := range []int{1, 2, 10} {
		assert.Equal([]int64{second, first, third}, search(f.visibleRequest, "prefix", limit), "page size %d", limit)
	}
}

// TestPersonNetworkLimitsCountVisibleNeighborsOnly fills the graph of a person
// with neighbors that sort first and that the request may not see.
func TestPersonNetworkLimitsCountVisibleNeighborsOnly(t *testing.T) {
	require := require.New(t)
	f := newScopedPeople(t)
	root := f.person(t, f.participant(t, "root", f.ownMessage))
	relate := func(name string, message int64) int64 {
		person, _, err := f.st.CreatePersonFromParticipantWithDisplayNameContext(t.Context(), f.participant(t, name, message), new(name))
		require.NoError(err)
		_, err = f.st.AddPersonRelationshipContext(t.Context(), store.PersonRelationshipInput{
			SourcePersonID: root, TargetPersonID: person.ID, TypeSlug: "friend", Source: store.ProvenanceUser, Actor: "user",
		})
		require.NoError(err)
		return person.ID
	}
	f.st.SetPersonNetworkBoundsForTest(3, 3)
	for i := range 5 {
		relate(fmt.Sprintf("a%03d", i), f.otherMessage)
	}
	neighbor := relate("zebra", f.ownMessage)
	options := store.PersonNetworkOptions{Depth: 1}
	all, err := f.st.GetPersonNetworkContext(t.Context(), root, options)
	require.NoError(err)
	require.True(all.Truncated)
	graph, err := f.st.GetPersonNetworkContext(f.visibleRequest, root, options)
	require.NoError(err)
	assert.False(t, graph.Truncated)
	require.Len(graph.Nodes, 2)
	assert.Equal(t, neighbor, graph.Nodes[1].EntityID)
}
