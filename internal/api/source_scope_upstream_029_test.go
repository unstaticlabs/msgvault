package api

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
)

// twoUserScopeFixture pairs each of two limited users with the source that the
// user sees and the source that only the other user sees.
type twoUserScopeFixture struct {
	routeScopeFixture

	users []twoUserScopeCase
}

type twoUserScopeCase struct {
	key, account, marker string
	source, hidden       routeScopeSource
}

func newTwoUserScopeFixture(t *testing.T) twoUserScopeFixture {
	t.Helper()
	f := twoUserScopeFixture{routeScopeFixture: newRouteScopeFixture(t)}
	f.users = []twoUserScopeCase{
		{routeScopeLimited, routeSeenAccount, "SEEN", f.seen, f.unseen},
		{routeScopeOther, routeUnseenAccount, "UNSEEN", f.unseen, f.seen},
	}
	return f
}

func getScoped[T any](t *testing.T, f twoUserScopeFixture, key, path string) T {
	t.Helper()
	status, body := f.get(t, key, path)
	require.Equal(t, http.StatusOK, status, "%s: %s", path, body)
	var answer T
	require.NoError(t, json.Unmarshal([]byte(body), &answer))
	return answer
}

func TestSourceStatusReportsSignInOfVisibleSourcesOnly(t *testing.T) {
	f := newTwoUserScopeFixture(t)
	type sourceRow struct {
		ID          int64 `json:"id"`
		NeedsSignIn bool  `json:"needs_sign_in"`
	}
	type answer struct {
		Sources []sourceRow `json:"sources"`
	}
	status := func(key string) []sourceRow {
		return getScoped[answer](t, f, key, "/api/v1/sources/status").Sources
	}
	require.NoError(t, f.st.FinishSyncOperation(t.Context(), f.unseen.job, "failed"))
	// Only the source of the second user needs a sign-in.
	require.NoError(t, f.st.RecordNotStartedSync(t.Context(), f.unseen.id,
		"token for "+routeUnseenAccount+" is expired or revoked; re-authorize with 'msgvault add-account "+routeUnseenAccount+" --force'"))
	assert.Equal(t, []sourceRow{{f.seen.id, false}}, status(routeScopeLimited))
	assert.Equal(t, []sourceRow{{f.unseen.id, true}}, status(routeScopeOther))
	assert.ElementsMatch(t, []sourceRow{{f.seen.id, false}, {f.unseen.id, true}}, status(routeScopeAdmin))
	assert.Empty(t, status(routeScopeEmpty))
}

func TestMessageRowsCarryRecipientsAndLabelsOfVisibleSourcesOnly(t *testing.T) {
	f := newTwoUserScopeFixture(t)
	for _, user := range f.users {
		recipient, err := f.st.EnsureParticipant(user.marker+"to@example.test", user.marker+"TO", "example.test")
		require.NoError(t, err)
		require.NoError(t, f.st.ReplaceMessageRecipients(user.source.message, "to", []int64{recipient}, []string{user.marker + "TO"}))
		_, err = f.st.DB().ExecContext(t.Context(), f.st.Rebind(
			`UPDATE messages SET sent_at = '2026-07-01 00:00:00', attachment_count = 2, has_attachments = TRUE WHERE id = ?`), user.source.message)
		require.NoError(t, err)
		// Both sources hold one label with the exact name and one with a longer name.
		exact, err := f.st.EnsureLabel(t.Context(), user.source.id, "exact", "Invoices", "user")
		require.NoError(t, err)
		longer, err := f.st.EnsureLabel(t.Context(), user.source.id, "longer", "Invoices/Paid", "user")
		require.NoError(t, err)
		require.NoError(t, f.st.ReplaceMessageLabels(user.source.message, []int64{exact}))
		conversation, err := f.st.EnsureConversation(t.Context(), user.source.id, user.marker+"-other", "Synthetic")
		require.NoError(t, err)
		other, err := f.st.UpsertMessageContext(t.Context(), &store.Message{
			SourceID: user.source.id, ConversationID: conversation, SourceMessageID: user.marker + "-m2", MessageType: "email",
		})
		require.NoError(t, err)
		require.NoError(t, f.st.ReplaceMessageLabels(other, []int64{longer}))
	}

	type row struct {
		ID              int64 `json:"id"`
		AttachmentCount int   `json:"attachment_count"`
		Recipients      struct {
			To []struct {
				Name string `json:"Name"`
			} `json:"to"`
		} `json:"recipients"`
	}
	type page struct {
		Messages []row `json:"messages"`
	}
	filter := "/api/v1/messages/filter?label=" + url.QueryEscape("Invoices")
	for _, user := range f.users {
		t.Run(user.marker, func(t *testing.T) {
			check := func(got row) {
				assert.Equal(t, user.source.message, got.ID)
				require.Len(t, got.Recipients.To, 1)
				assert.Equal(t, user.marker+"TO", got.Recipients.To[0].Name)
			}
			rows := getScoped[page](t, f, user.key, filter).Messages
			require.Len(t, rows, 1, "the exact label matches neither the longer name nor the other source")
			check(rows[0])
			assert.Equal(t, 2, rows[0].AttachmentCount)
			check(getScoped[row](t, f, user.key, fmt.Sprintf("/api/v1/messages/%d", user.source.message)))

			status, _ := f.get(t, user.key, fmt.Sprintf("/api/v1/messages/%d", user.hidden.message))
			assert.Equal(t, http.StatusNotFound, status)
			hidden := getScoped[page](t, f, user.key, fmt.Sprintf("%s&source_id=%d", filter, user.hidden.id))
			assert.Empty(t, hidden.Messages)
		})
	}
	assert.Len(t, getScoped[page](t, f, routeScopeAdmin, filter).Messages, 2)
	assert.Empty(t, getScoped[page](t, f, routeScopeEmpty, filter).Messages)
}

func TestLiveExploreLargePagesStayInVisibleSources(t *testing.T) {
	srv := newLiveExploreScopeServer(t)
	st, ok := srv.store.(*store.Store)
	require.True(t, ok)
	const perSource = 700
	// The rows of both sources alternate in time, so each page meets hidden rows.
	_, err := st.DB().ExecContext(t.Context(), `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < ?)
		INSERT INTO messages(source_id,source_message_id,conversation_id,message_type,subject,snippet,sent_at)
		SELECT s.id, 'bulk-'||i, s.id, 'email', 'Bulk', 'bulk', datetime('2026-06-01', '+'||(i*2+s.id)||' minutes') FROM n, sources s`, perSource-1)
	require.NoError(t, err)

	cursors := map[string]string{}
	for key, source := range map[string]int64{principalScopeAlice: 1, principalScopeBob: 2} {
		code, first, body := postExploreAs(t, srv, key, `{"limit":600}`)
		require.Equal(t, http.StatusOK, code, body)
		require.Len(t, first.Rows, 600)
		require.NotEmpty(t, first.NextCursor)
		cursors[key] = first.NextCursor
		// The page size changes in the middle of the list.
		seen := map[string]bool{}
		rows, cursor := first.Rows, first.NextCursor
		for _, limit := range []int{50, 5000} {
			var next ExploreHTTPResponse
			code, next, body = postExploreAs(t, srv, key, fmt.Sprintf(`{"limit":%d,"cursor":%q}`, limit, cursor))
			require.Equal(t, http.StatusOK, code, body)
			rows, cursor = append(rows, next.Rows...), next.NextCursor
		}
		assert.Empty(t, cursor)
		assert.Len(t, rows, perSource)
		for _, row := range rows {
			assert.Equal(t, source, row.SourceID)
			assert.False(t, seen[row.Key], "row %s appears twice", row.Key)
			seen[row.Key] = true
		}
	}
	// A cursor from another user never opens the source of that user.
	code, page, body := postExploreAs(t, srv, principalScopeAlice, fmt.Sprintf(`{"limit":5000,"cursor":%q}`, cursors[principalScopeBob]))
	if code == http.StatusOK {
		for _, row := range page.Rows {
			assert.Equal(t, int64(1), row.SourceID)
		}
	} else {
		assert.Equal(t, http.StatusBadRequest, code, body)
	}
}
