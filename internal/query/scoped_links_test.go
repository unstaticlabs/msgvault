package query_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

// A scoped engine must resolve imported links inside its own sources even when
// the caller's context carries no source scope: the engine is the boundary.
func TestScopedEngineDetailDoesNotLinkHiddenSources(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	f := storetest.New(t)
	hiddenSource, err := f.Store.GetOrCreateSource("gmail", "hidden-links@example.test")
	requirements.NoError(err)
	hiddenConversation, err := f.Store.EnsureConversation(t.Context(), hiddenSource.ID, "hidden-links", "Hidden")
	requirements.NoError(err)
	own := f.NewMessage().WithSourceMessageID("own-link").Create(t, f.Store)
	hidden := storetest.NewMessage(hiddenSource.ID, hiddenConversation).WithSourceMessageID("hidden-link").Create(t, f.Store)
	for id, rfc := range map[int64]string{own: "own-link@example.test", hidden: "hidden-link@example.test"} {
		_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET rfc822_message_id = ? WHERE id = ?`), rfc, id)
		requirements.NoError(err)
	}
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`INSERT INTO import_message_links(message_id, target_source, target_id) VALUES (?, '', ?)`), own, "hidden-link@example.test")
	requirements.NoError(err)

	inner := originalEngine(f)
	unscoped, err := inner.GetMessage(t.Context(), own)
	requirements.NoError(err)
	requirements.Equal([]int64{hidden}, unscoped.LinkedMessageIDs, "the fixture links across sources")

	for _, visible := range [][]int64{{f.Source.ID}, {}} {
		scoped := query.NewScopedEngine(inner, visible)
		byID, err := scoped.GetMessage(t.Context(), own)
		requirements.NoError(err)
		bySource, err := scoped.GetMessageBySourceID(t.Context(), "own-link", nil)
		requirements.NoError(err)
		if len(visible) == 0 {
			assertions.Nil(byID, "an empty binding sees nothing")
			assertions.Nil(bySource)
			continue
		}
		requirements.NotNil(byID)
		requirements.NotNil(bySource)
		assertions.Empty(byID.LinkedMessageIDs)
		assertions.Empty(bySource.LinkedMessageIDs)
	}
}
