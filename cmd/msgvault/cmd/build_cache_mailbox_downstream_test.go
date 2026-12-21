package cmd

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
)

func TestBuildCacheMailboxMutationRefreshesAtSameMessageID(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "mailbox.db")
	cache := filepath.Join(dir, "analytics")
	st, err := store.Open(dbPath)
	requirements.NoError(err)
	defer func() { requirements.NoError(st.Close()) }()
	requirements.NoError(st.InitSchema())
	source, err := st.GetOrCreateSource("gmail", "mailbox@example.com")
	requirements.NoError(err)
	conv, err := st.EnsureConversation(t.Context(), source.ID, "mailbox-thread", "[QA] Mailbox")
	requirements.NoError(err)
	id, err := st.UpsertMessage(&store.Message{SourceID: source.ID, ConversationID: conv, SourceMessageID: "mailbox-message", MessageType: "email", Subject: sql.NullString{String: "[QA] mailbox", Valid: true}, SentAt: sql.NullTime{Time: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC), Valid: true}})
	requirements.NoError(err)
	label, err := st.EnsureLabel(t.Context(), source.ID, "INBOX", "INBOX", "system")
	requirements.NoError(err)
	unreadLabel, err := st.EnsureLabel(t.Context(), source.ID, "UNREAD", "UNREAD", "system")
	requirements.NoError(err)
	requirements.NoError(st.AddMessageLabels(t.Context(), id, []int64{label, unreadLabel}))
	first, err := buildCache(t.Context(), dbPath, cache, false)
	requirements.NoError(err)
	requirements.False(first.Skipped)
	countInbox := func() int64 {
		engine, err := query.NewDuckDBEngine(t.Context(), cache, dbPath, nil)
		requirements.NoError(err)
		defer func() { requirements.NoError(engine.Close()) }()
		rows, err := engine.Aggregate(context.Background(), query.ViewLabels, query.DefaultAggregateOptions())
		requirements.NoError(err)
		for _, row := range rows {
			if row.Key == "INBOX" {
				return row.Count
			}
		}
		return 0
	}
	state := func() []string {
		engine, err := query.NewDuckDBEngine(t.Context(), cache, dbPath, nil)
		requirements.NoError(err)
		defer func() { requirements.NoError(engine.Close()) }()
		result, err := engine.Explore(context.Background(), query.ExploreRequest{})
		requirements.NoError(err)
		requirements.Len(result.Rows, 1)
		assertions.Equal(source.ID, result.Rows[0].SourceID)
		requirements.NotNil(result.Rows[0].AnchorMessageID)
		assertions.Equal(id, *result.Rows[0].AnchorMessageID)
		return []string{result.Rows[0].InboxState, result.Rows[0].ReadState}
	}
	assertions.Equal(int64(1), countInbox())
	assertions.Equal([]string{"inbox", "unread"}, state())
	removed, err := st.RemoveLabelBySourceMessageIDs(source.ID, "INBOX", []string{"mailbox-message"})
	requirements.NoError(err)
	requirements.Equal(int64(1), removed)
	rebuilt, err := buildCache(t.Context(), dbPath, cache, false)
	requirements.NoError(err)
	requirements.False(rebuilt.Skipped, "the ordinary build must refresh changed existing mailbox facts without a new message ID")
	assertions.Equal(first.MaxMessageID, rebuilt.MaxMessageID)
	assertions.Zero(countInbox())
	assertions.Equal([]string{"outside", "unread"}, state())
	repeated, err := buildCache(t.Context(), dbPath, cache, false)
	requirements.NoError(err)
	assertions.True(repeated.Skipped, "unchanged mailbox facts keep the ordinary no-op path")
}

func TestBuildCacheThreeAccountInboxStateFilters(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "inboxes.db")
	cache := filepath.Join(dir, "analytics")
	st, err := store.Open(dbPath)
	requirements.NoError(err)
	defer func() { requirements.NoError(st.Close()) }()
	requirements.NoError(st.InitSchema())
	var sources, inboxIDs, unreadIDs, combinedIDs []int64
	for account := range 3 {
		source, err := st.GetOrCreateSource("gmail", fmt.Sprintf("account-%d@example.com", account))
		requirements.NoError(err)
		sources = append(sources, source.ID)
		conv, err := st.EnsureConversation(t.Context(), source.ID, "same-provider-thread", "[QA] Same subject across accounts")
		requirements.NoError(err)
		inbox, err := st.EnsureLabel(t.Context(), source.ID, "INBOX", "INBOX", "system")
		requirements.NoError(err)
		unread, err := st.EnsureLabel(t.Context(), source.ID, "UNREAD", "UNREAD", "system")
		requirements.NoError(err)
		for item := range 3 {
			id, err := st.UpsertMessage(&store.Message{SourceID: source.ID, ConversationID: conv, SourceMessageID: fmt.Sprintf("item-%d", item), MessageType: "email", Subject: sql.NullString{String: "[QA] Independent inbox copies", Valid: true}, SentAt: sql.NullTime{Time: time.Date(2026, 1, 1, 12, item, 0, 0, time.UTC), Valid: true}})
			requirements.NoError(err)
			var labels []int64
			if item != 2 {
				labels = append(labels, inbox)
				inboxIDs = append(inboxIDs, id)
			}
			if item != 1 {
				labels = append(labels, unread)
				unreadIDs = append(unreadIDs, id)
			}
			if item == 0 {
				combinedIDs = append(combinedIDs, id)
			}
			requirements.NoError(st.AddMessageLabels(t.Context(), id, labels))
		}
	}
	_, err = buildCache(t.Context(), dbPath, cache, false)
	requirements.NoError(err)
	engine, err := query.NewDuckDBEngine(t.Context(), cache, dbPath, nil)
	requirements.NoError(err)
	defer func() { requirements.NoError(engine.Close()) }()
	for _, test := range []struct {
		name    string
		context query.Context
		want    []int64
	}{
		{"Inbox only", query.Context{SourceIDs: sources, InboxStates: []string{"inbox"}}, inboxIDs},
		{"Unread only", query.Context{SourceIDs: sources, ReadStates: []string{"unread"}}, unreadIDs},
		{"Inbox and Unread", query.Context{SourceIDs: sources, InboxStates: []string{"inbox"}, ReadStates: []string{"unread"}}, combinedIDs},
	} {
		t.Run(test.name, func(t *testing.T) {
			result, err := engine.Explore(context.Background(), query.ExploreRequest{Context: test.context})
			requirements.NoError(err)
			var ids []int64
			for _, row := range result.Rows {
				requirements.NotNil(row.AnchorMessageID)
				ids = append(ids, *row.AnchorMessageID)
				assertions.Contains(sources, row.SourceID)
				assertions.Equal("gmail", row.SourceType)
				assertions.NotEmpty(row.SourceIdentifier)
			}
			assertions.ElementsMatch(test.want, ids)
			assertions.Equal(int64(len(test.want)), result.TotalCount)
		})
	}
}

// A prior publication has neither state column. Rebuilding at the same message
// watermark must replace its shape before an analytical reader uses it.
