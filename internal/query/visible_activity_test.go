package query

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/sourcescope"
)

// One transcript of another source joins two visible ones. The relation that
// replaces the cached groups must still name every transcript: with a few rows
// for many transcripts, the scores of a large archive ran out of memory.
func TestVisibleMeetingGroupsNameEveryTranscript(t *testing.T) {
	const transcripts, people = 60, 20
	require := require.New(t)
	b := NewTestDataBuilder(t).WithRelationshipIndex()
	visible, other := b.AddSource("visible@example.test"), b.AddSource("other@example.test")
	owner := b.AddParticipant("owner@example.test", "example.test", "Owner")
	b.AddOwnerParticipant(visible, owner)
	b.AddOwnerParticipant(other, owner)
	for i := range people {
		b.AddParticipant(fmt.Sprintf("person%d@example.test", i), "example.test", fmt.Sprintf("Person %d", i))
	}
	base := time.Now().UTC().AddDate(0, 0, -400)
	var messages []int64
	for i := range transcripts + 1 {
		source := visible
		if i == transcripts {
			source = other
		}
		id := b.AddMessage(MessageOpt{
			SourceID: source, MessageType: "meeting_transcript", ConversationType: "meeting", ConversationID: int64(i + 1),
			SentAt: base.Add(time.Duration(i) * time.Hour), SenderID: &owner, IsFromMe: true,
		})
		b.AddFrom(id, owner, "Owner")
		b.AddTo(id, owner+1+int64(i%people), "")
		messages = append(messages, id)
	}
	first, second, joining := messages[0], messages[1], messages[transcripts]
	b.meetingGroups = fmt.Sprintf(`(SELECT id::BIGINT AS message_id, (CASE WHEN id IN (%d, %d) THEN %d ELSE id END)::BIGINT AS group_id
		FROM range(%d, %d) AS transcripts(id))`, second, joining, first, first, joining+1)
	engine := b.BuildEngine()
	groupings := 0
	apart := func(_ context.Context, ids []int64) (map[int64]int64, error) {
		groupings++
		groups := make(map[int64]int64, len(ids))
		for _, id := range ids {
			groups[id] = id
		}
		return groups, nil
	}
	limited, ok := NewScopedEngineWithPeople(engine, []int64{visible}, nil, apart).(PeopleAnalyzer)
	require.True(ok)
	ctx := context.WithValue(sourcescope.WithSourceIDs(t.Context(), []int64{visible}), meetingGrouperKey{}, MeetingGrouper(apart))
	counts, err := engine.limitActivitySQL(ctx, "SELECT count(DISTINCT message_id), count(DISTINCT group_id) FROM "+engine.datasetSQL(identityindex.DatasetMeetingGroups))
	require.NoError(err)
	var named, groups int
	require.NoError(engine.db.QueryRowContext(ctx, counts).Scan(&named, &groups))
	require.Equal(transcripts+1, named)
	// The transcript of the other source keeps the cached group.
	require.Equal(transcripts, groups)

	for range 2 {
		found, err := limited.SearchPeople(t.Context(), PersonSearchRequest{Query: "person", Page: PageSpec{Limit: 5}})
		require.NoError(err)
		require.Len(found.Rows, 5)
		require.Positive(found.Rows[0].CurrentRelationshipTemperature)
		person, err := limited.GetPerson(t.Context(), found.Rows[0].ID, Context{}, nil)
		require.NoError(err)
		require.Equal(found.Rows[0].CurrentRelationshipTemperature, person.CurrentRelationshipTemperature)
	}
	require.Equal(1, groupings, "the engine keeps the visible activity of a cache revision")
}

func TestChangedMeetingGroups(t *testing.T) {
	for name, test := range map[string]struct {
		cached, visible map[int64]int64
		want            [][]int64
	}{
		"same groups":                  {map[int64]int64{2: 2, 3: 2, 4: 4}, map[int64]int64{2: 2, 3: 2, 4: 4}, nil},
		"first copy in another source": {map[int64]int64{2: 1, 3: 1, 4: 4}, map[int64]int64{2: 2, 3: 2, 4: 4}, nil},
		"joined by another source":     {map[int64]int64{2: 1, 3: 1, 4: 4}, map[int64]int64{2: 2, 3: 3, 4: 4}, [][]int64{{2, 2}, {3, 3}}},
		"split by another source":      {map[int64]int64{2: 2, 3: 3, 4: 4}, map[int64]int64{2: 2, 3: 2, 4: 4}, [][]int64{{2, 2}, {3, 2}}},
		"other members":                {map[int64]int64{2: 2, 3: 2, 4: 4}, map[int64]int64{2: 2, 3: 3, 4: 3}, [][]int64{{2, 2}, {3, 3}, {4, 3}}},
	} {
		assert.Equal(t, test.want, changedMeetingGroups([]int64{2, 3, 4}, test.cached, test.visible), name)
	}
}
