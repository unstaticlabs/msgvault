package api

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

// The live Explore engine is SQLite-only, so this fixture is too.
func newLiveExploreScopeServer(t *testing.T) *Server {
	t.Helper()
	requirements := require.New(t)
	path := filepath.Join(t.TempDir(), "archive.db")
	st := testutil.NewSQLiteTestStoreAt(t, path)
	_, err := st.DB().ExecContext(t.Context(), `INSERT INTO sources(id,source_type,identifier) VALUES(1,'gmail','one@example.test'),(2,'gmail','two@example.test');
 INSERT INTO conversations(id,source_id,source_conversation_id,conversation_type) VALUES(1,1,'thread-one','email_thread'),(2,2,'thread-two','email_thread');
 INSERT INTO messages(id,source_id,source_message_id,conversation_id,message_type,subject,snippet,sent_at) VALUES
 (1,1,'m1',1,'email','Alpha one','alpha','2026-07-01T00:00:00Z'),(2,2,'m2',2,'email','Beta two','beta','2026-07-02T00:00:00Z');`)
	requirements.NoError(err)
	for _, user := range []struct {
		subject, email string
		source         int64
	}{{"alice", "alice@example.test", 1}, {"bob", "bob@example.test", 2}} {
		record, err := st.RecordUserLogin(t.Context(), store.UserLogin{
			Issuer: "https://idp.example.test", Subject: user.subject, Email: user.email, DisplayName: user.subject, Role: "member",
		})
		requirements.NoError(err)
		requirements.NoError(st.SetUserSources(t.Context(), record.ID, []int64{user.source}))
	}
	engine := query.NewLiveExploreEngine(st.DB(), path)
	t.Cleanup(func() { requirements.NoError(engine.Close()) })
	cfg := &config.Config{
		Server: config.ServerConfig{APIKey: principalScopeAdmin},
		Auth: config.AuthConfig{APIKeys: []config.APIKeyConfig{
			{Name: "alice-key", Key: principalScopeAlice, Role: "member", User: "alice@example.test"},
			{Name: "bob-key", Key: principalScopeBob, Role: "member", User: "bob@example.test"},
		}},
	}
	srv := NewServerWithOptions(ServerOptions{Config: cfg, Store: st, UserStore: st, Engine: engine, Logger: testLogger()})
	t.Cleanup(func() { requirements.NoError(srv.Shutdown(context.WithoutCancel(t.Context()))) })
	srv.SetAnalyticsEngine(engine, AnalyticsModeSQLFallback)
	return srv
}

func postExploreAs(t *testing.T, srv *Server, key, body string) (int, ExploreHTTPResponse, string) {
	t.Helper()
	response := performSessionRequest(t, srv, http.MethodPost, "/api/v1/explore", []byte(body), withKey(key), false)
	var page ExploreHTTPResponse
	if response.Code == http.StatusOK {
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &page))
	}
	return response.Code, page, response.Body.String()
}

func TestLiveExploreServesScopedUsersTheirOwnSources(t *testing.T) {
	srv := newLiveExploreScopeServer(t)
	for _, tc := range []struct {
		key  string
		want []int64
	}{
		{principalScopeAdmin, []int64{1, 2}},
		{principalScopeAlice, []int64{1}},
		{principalScopeBob, []int64{2}},
	} {
		code, page, body := postExploreAs(t, srv, tc.key, `{}`)
		require.Equal(t, http.StatusOK, code, body)
		var got []int64
		for _, row := range page.Rows {
			got = append(got, row.SourceID)
		}
		assert.ElementsMatch(t, tc.want, got, tc.key)
	}
	// A request naming a source the user cannot see matches nothing.
	code, page, body := postExploreAs(t, srv, principalScopeAlice, `{"filters":[{"dimension":"source","values":["2"]}]}`)
	require.Equal(t, http.StatusOK, code, body)
	assert.Empty(t, page.Rows)
}

func TestLiveExploreWithoutVisibleSourcesIsEmptyNotEverything(t *testing.T) {
	srv := newLiveExploreScopeServer(t)
	st, ok := srv.store.(*store.Store)
	require.True(t, ok)
	alice, err := st.GetUserByEmail(t.Context(), "alice@example.test")
	require.NoError(t, err)
	require.NoError(t, st.SetUserSources(t.Context(), alice.ID, []int64{}))
	srv.visibility.reset()
	code, page, body := postExploreAs(t, srv, principalScopeAlice, `{}`)
	require.Equal(t, http.StatusOK, code, body)
	assert.Empty(t, page.Rows)
	if page.TotalCount != nil {
		assert.Zero(t, *page.TotalCount)
	}
}

func TestLiveExploreRefusesRelatedEmailRowsInsteadOfIgnoringThem(t *testing.T) {
	srv := newLiveExploreScopeServer(t)
	for _, key := range []string{principalScopeAdmin, principalScopeAlice} {
		code, _, body := postExploreAs(t, srv, key,
			`{"filters":[{"dimension":"row_unit","values":["email_work_item"]},{"dimension":"handling_state","values":["actionable"]}]}`)
		assert.Equal(t, http.StatusServiceUnavailable, code, key+" "+body)
		assert.Contains(t, body, "analytical_cache_unavailable", key)
	}
}
