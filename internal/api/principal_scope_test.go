package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/syncalert"
	"go.kenn.io/msgvault/internal/testutil"
)

// principalScopeFixture holds two users bound to two different sources. Each
// source has one message, and the two messages are explicitly linked, so every
// read path has a hidden peer to leak.
type principalScopeFixture struct {
	srv                *Server
	st                 *store.Store
	one, two           int64
	messageOne, msgTwo int64
}

const (
	principalScopeAlice = "alice-scope-key"
	principalScopeBob   = "bob-scope-key"
	principalScopeAdmin = "admin-scope-key"
)

func newPrincipalScopeFixture(t *testing.T) principalScopeFixture {
	t.Helper()
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	sourceOne, messageOne, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "one@example.test", "m1", "needle alpha", "needle body one")
	requirements.NoError(err)
	sourceTwo, messageTwo, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "two@example.test", "m2", "needle beta", "needle body two")
	requirements.NoError(err)
	for id, rfc := range map[int64]string{messageOne: "one-scope@example.test", messageTwo: "two-scope@example.test"} {
		_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET rfc822_message_id = ? WHERE id = ?`), rfc, id)
		requirements.NoError(err)
	}
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO import_message_links(message_id, target_source, target_id) VALUES (?, '', ?)`), messageOne, "two-scope@example.test")
	requirements.NoError(err)
	for _, user := range []struct {
		subject, email string
		source         int64
	}{{"alice", "alice@example.test", sourceOne.ID}, {"bob", "bob@example.test", sourceTwo.ID}} {
		record, err := st.RecordUserLogin(t.Context(), store.UserLogin{
			Issuer: "https://idp.example.test", Subject: user.subject, Email: user.email, DisplayName: user.subject, Role: "member",
		})
		requirements.NoError(err)
		requirements.NoError(st.SetUserSources(t.Context(), record.ID, []int64{user.source}))
	}
	cfg := &config.Config{
		Server: config.ServerConfig{APIKey: principalScopeAdmin},
		Auth: config.AuthConfig{APIKeys: []config.APIKeyConfig{
			{Name: "alice-key", Key: principalScopeAlice, Role: "member", User: "alice@example.test"},
			{Name: "bob-key", Key: principalScopeBob, Role: "member", User: "bob@example.test"},
		}},
	}
	srv := NewServerWithOptions(ServerOptions{
		Config: cfg, Store: st, UserStore: st, Engine: query.NewEngine(st.DB(), st.IsPostgreSQL()), Logger: testLogger(),
	})
	t.Cleanup(func() { requirements.NoError(srv.Shutdown(context.WithoutCancel(t.Context()))) })
	return principalScopeFixture{srv: srv, st: st, one: sourceOne.ID, two: sourceTwo.ID, messageOne: messageOne, msgTwo: messageTwo}
}

func (f principalScopeFixture) get(t *testing.T, key, path string) (int, []byte) {
	t.Helper()
	response := performSessionRequest(t, f.srv, http.MethodGet, path, nil, withKey(key), false)
	return response.Code, response.Body.Bytes()
}

type linkedMessageBody struct {
	LinkedMessageIDs []int64 `json:"linked_message_ids"`
}

func TestScopedPrincipalNeverSeesLinkedMessagesOfHiddenSources(t *testing.T) {
	f := newPrincipalScopeFixture(t)
	for _, route := range []struct{ name, path string }{
		{"message", "/api/v1/messages/%d"},
		{"cli message", "/api/v1/cli/message?id=%d"},
	} {
		t.Run(route.name, func(t *testing.T) {
			read := func(key string, id int64) []int64 {
				code, body := f.get(t, key, fmt.Sprintf(route.path, id))
				require.Equal(t, http.StatusOK, code, string(body))
				var detail linkedMessageBody
				require.NoError(t, json.Unmarshal(body, &detail))
				return detail.LinkedMessageIDs
			}
			assert.Equal(t, []int64{f.msgTwo}, read(principalScopeAdmin, f.messageOne), "the administrator sees the link")
			assert.Empty(t, read(principalScopeAlice, f.messageOne), "the link target is in a source Alice cannot see")
			assert.Empty(t, read(principalScopeBob, f.msgTwo), "the link source is in a source Bob cannot see")
		})
	}
}

func TestScopedPrincipalAutoSearchFallbackKeepsSourceScope(t *testing.T) {
	f := newPrincipalScopeFixture(t)
	for _, tc := range []struct {
		key  string
		want []int64
	}{
		{principalScopeAdmin, []int64{f.messageOne, f.msgTwo}},
		{principalScopeAlice, []int64{f.messageOne}},
		{principalScopeBob, []int64{f.msgTwo}},
	} {
		for _, mode := range []string{"fts", "auto"} {
			code, body := f.get(t, tc.key, "/api/v1/search?q=needle&mode="+mode)
			require.Equal(t, http.StatusOK, code, string(body))
			var result SearchResult
			require.NoError(t, json.Unmarshal(body, &result))
			var got []int64
			for _, message := range result.Messages {
				got = append(got, message.ID)
			}
			assert.ElementsMatch(t, tc.want, got, "mode=%s key=%s", mode, tc.key)
			assert.Equal(t, int64(len(tc.want)), result.Total, "mode=%s key=%s", mode, tc.key)
		}
	}
}

func TestScopedPrincipalWithoutSourcesSeesNoSearchOrLinks(t *testing.T) {
	f := newPrincipalScopeFixture(t)
	alice, err := f.st.GetUserByEmail(t.Context(), "alice@example.test")
	require.NoError(t, err)
	require.NoError(t, f.st.SetUserSources(t.Context(), alice.ID, []int64{}))
	f.srv.visibility.reset()
	for _, mode := range []string{"fts", "auto"} {
		code, body := f.get(t, principalScopeAlice, "/api/v1/search?q=needle&mode="+mode)
		require.Equal(t, http.StatusOK, code, string(body))
		var result SearchResult
		require.NoError(t, json.Unmarshal(body, &result))
		assert.Empty(t, result.Messages, mode)
		assert.Zero(t, result.Total, mode)
	}
	code, _ := f.get(t, principalScopeAlice, "/api/v1/messages/"+strconv.FormatInt(f.messageOne, 10))
	assert.Equal(t, http.StatusNotFound, code, "an empty binding means nothing is visible")
}

func TestScopedPrincipalHealthHidesSourceDiagnostics(t *testing.T) {
	f := newPrincipalScopeFixture(t)
	f.srv.syncAlerts = func() syncalert.Snapshot {
		return syncalert.Snapshot{
			Failing: []syncalert.Source{{
				SourceType: "imap", Identifier: "two@example.test", ConsecutiveFailures: syncalert.FailingThreshold,
				FailingSince: time.Now().UTC(), LastError: "synthetic provider failure",
			}},
			Attention: []syncalert.AttentionSource{{
				SourceID: f.two, SourceType: "imap", Identifier: "two@example.test",
				Reason: syncalert.AttentionReasonReanchorRequired, Hint: "synthetic hint",
			}},
		}
	}
	code, body := f.get(t, principalScopeAdmin, "/api/v1/health")
	require.Equal(t, http.StatusOK, code, string(body))
	var admin HealthResponse
	require.NoError(t, json.Unmarshal(body, &admin))
	assert.NotEmpty(t, admin.FailingSources)
	assert.NotEmpty(t, admin.AttentionSources)
	for _, key := range []string{principalScopeAlice, principalScopeBob} {
		code, body = f.get(t, key, "/api/v1/health")
		require.Equal(t, http.StatusOK, code, string(body))
		var scoped HealthResponse
		require.NoError(t, json.Unmarshal(body, &scoped))
		assert.Empty(t, scoped.FailingSources, key)
		assert.Empty(t, scoped.AttentionSources, key)
		assert.NotContains(t, string(body), "two@example.test", key)
		assert.NotContains(t, string(body), "synthetic provider failure", key)
	}
}

// The same boundary closes the conversation and task routes, the unfiltered
// identity list and the source ids of /cli/collections. It does not claim
// /cli/identities?source_id= or hidden collection names, which are tracked
// separately.
func TestScopedPrincipalBoundaryCoversConversationTaskIdentityAndCollectionSourceIDs(t *testing.T) {
	f := newPrincipalScopeFixture(t)
	var conversation int64
	require.NoError(t, f.st.DB().QueryRowContext(t.Context(), f.st.Rebind("SELECT conversation_id FROM messages WHERE id = ?"), f.msgTwo).Scan(&conversation))
	id := strconv.FormatInt(f.msgTwo, 10)
	for _, route := range []struct {
		path   string
		status int
	}{
		{"/api/v1/conversations/" + strconv.FormatInt(conversation, 10) + "?anchor=" + id, http.StatusNotFound},
		{"/api/v1/messages/" + id + "/tasks", http.StatusNotFound},
		{"/api/v1/cli/identities", http.StatusOK},
		{"/api/v1/cli/collections", http.StatusOK},
		{"/api/v1/cli/accounts", http.StatusOK},
	} {
		code, body := f.get(t, principalScopeAlice, route.path)
		assert.Equal(t, route.status, code, route.path)
		assert.NotContains(t, string(body), "two@example.test", route.path)
		assert.NotContains(t, string(body), "needle beta", route.path)
	}
	code, body := f.get(t, principalScopeAlice, "/api/v1/cli/collections")
	require.Equal(t, http.StatusOK, code)
	var collections struct {
		Collections []struct {
			SourceIDs []int64 `json:"source_ids"`
		} `json:"collections"`
	}
	require.NoError(t, json.Unmarshal(body, &collections))
	for _, collection := range collections.Collections {
		assert.NotContains(t, collection.SourceIDs, f.two)
	}
}
