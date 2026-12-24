package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/sourcescope"
)

// After a dedup hide or undo, fast search reads live SQLite instead of the
// cache. Both paths must return only the sources that the caller may read.
func TestDaemonFastSearchKeepsSourceScopeAfterDedup(t *testing.T) {
	ctx := t.Context()
	c, st := openTestDaemonAnalyticsStore(t)
	_, err := st.DB().ExecContext(ctx, `
		INSERT INTO sources (id, source_type, identifier) VALUES
			(1, 'gmail', 'reader@example.test'), (2, 'gmail', 'other@example.test');
		INSERT INTO conversations (id, source_id, source_conversation_id, conversation_type) VALUES
			(1, 1, 'thread', 'email_thread'), (2, 2, 'thread', 'email_thread');
		INSERT INTO messages (id, source_id, conversation_id, source_message_id, message_type, sent_at, subject) VALUES
			(1, 1, 1, 'first', 'email', '2024-01-01', 'Cedar'),
			(2, 1, 1, 'second', 'email', '2024-01-02', 'Cedar'),
			(3, 2, 2, 'hidden', 'email', '2024-01-03', 'Cedar');`)
	require.NoError(t, err)
	_, err = buildCache(ctx, c.DatabaseDSN(), c.AnalyticsDir(), true)
	require.NoError(t, err)
	engine, err := openDaemonDuckDBEngine(ctx, c, st)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, engine.Close()) })

	check := func(t *testing.T, visible []int64, want ...int64) {
		t.Helper()
		scoped := query.NewScopedEngine(engine, visible)
		scopedCtx := sourcescope.WithSourceIDs(ctx, visible)
		q := search.Parse("cedar")
		rows, err := scoped.SearchFast(scopedCtx, q, query.MessageFilter{}, 10, 0)
		require.NoError(t, err)
		ids := make([]int64, 0, len(rows))
		for _, row := range rows {
			ids = append(ids, row.ID)
		}
		assert.ElementsMatch(t, want, ids)
		total, err := scoped.SearchFastCount(scopedCtx, q, query.MessageFilter{})
		require.NoError(t, err)
		assert.EqualValues(t, len(want), total)
		page, err := scoped.SearchFastWithStats(scopedCtx, q, "cedar", query.MessageFilter{}, query.ViewSenders, 10, 0)
		require.NoError(t, err)
		assert.EqualValues(t, len(want), page.TotalCount)
		assert.Len(t, page.Messages, len(want))
		if page.Stats != nil {
			assert.EqualValues(t, len(want), page.Stats.MessageCount)
		}
	}
	t.Run("cache", func(t *testing.T) {
		check(t, []int64{1}, 1, 2)
		check(t, nil)
	})
	_, err = st.MergeDuplicates(ctx, 1, []int64{2}, "batch")
	require.NoError(t, err)
	t.Run("live SQLite", func(t *testing.T) {
		check(t, []int64{1}, 1)
		check(t, []int64{2}, 3)
		check(t, nil)
	})
}
