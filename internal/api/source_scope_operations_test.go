package api

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/authz"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/vector/personsearch"
)

// TestBusyAnswerNamesTheOperationForAdministratorsOnly holds the gate as a
// scheduled sync does and sends requests that wait for it.
func TestBusyAnswerNamesTheOperationForAdministratorsOnly(t *testing.T) {
	limit := operationGateWaitLimit
	operationGateWaitLimit = time.Millisecond
	t.Cleanup(func() { operationGateWaitLimit = limit })
	require := require.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "own@example.test")
	require.NoError(err)
	user, err := st.RecordUserLogin(t.Context(), store.UserLogin{
		Issuer: "https://idp.example.test", Subject: "limited", Email: "limited@users.example.test", Role: "member",
	})
	require.NoError(err)
	require.NoError(st.SetUserSources(t.Context(), user.ID, []int64{source.ID}))
	gate := NewSerialOperationGate()
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{
			Server: config.ServerConfig{APIKey: "admin-key-value"},
			Auth: config.AuthConfig{APIKeys: []config.APIKeyConfig{
				{Name: "member", Key: "member-key-value", Role: "member", User: "limited@users.example.test"},
				{Name: "viewer", Key: "viewer-key-value", Role: "viewer", User: "limited@users.example.test"},
				{Name: "unbound", Key: "unbound-key-value", Role: "member"},
				{Name: "sidecar", Key: "sidecar-key-value", Role: "admin", OnBehalfOf: true},
			}},
		},
		Store: st, UserStore: st, OperationGate: gate, Logger: testLogger(),
	})
	t.Cleanup(func() { require.NoError(srv.Shutdown(context.WithoutCancel(t.Context()))) })
	const label = "scheduled sync of other@example.test"
	release, ok := gate.BeginLabeledWorkContext(t.Context(), label)
	require.True(ok)
	t.Cleanup(release)

	const search, create, view = "/api/v1/people/search", "/api/v1/people", "/api/v1/saved-views"
	for name, caller := range map[string]struct {
		headers http.Header
		paths   []string
		named   bool
	}{
		"administrator": {withKey("admin-key-value"), []string{search, create, view}, true},
		"member":        {withKey("member-key-value"), []string{search, create, view}, false},
		"viewer":        {withKey("viewer-key-value"), []string{search}, false},
		"no source":     {withKey("unbound-key-value"), []string{search, create, view}, false},
		"acting user": {
			withKey("sidecar-key-value", authz.ActingUserHeader, "limited@users.example.test"),
			[]string{search, create, view}, false,
		},
	} {
		t.Run(name, func(t *testing.T) {
			for _, path := range caller.paths {
				response := performSessionRequest(t, srv, http.MethodPost, path, []byte(`{}`), caller.headers, false)
				assert.Equal(t, http.StatusServiceUnavailable, response.Code, path)
				assert.Contains(t, response.Body.String(), "operation_in_progress", path)
				if caller.named {
					assert.Contains(t, response.Body.String(), label+" has been running for", path)
				} else {
					assert.Contains(t, response.Body.String(), `"another operation is running"`, path)
				}
			}
		})
	}
}

func TestPersonIndexCountsAreForAdministratorsOnly(t *testing.T) {
	f := newPeopleScopeFixture(t)
	f.srv.vectorStatus = VectorStatusReady
	search := func(key string, rejected int64) string {
		f.srv.personSearchEngine = &fakePersonSearchEngine{err: &personsearch.CoverageIncompleteError{Rejected: rejected}}
		status, body := f.send(t, key, http.MethodPost, "/api/v1/people/search", `{"query":"name"}`)
		assert.Equal(t, http.StatusServiceUnavailable, status, body)
		assert.Contains(t, body, "index_building")
		return body
	}
	assert.Contains(t, search(routeScopeAdmin, 4321), "4321")
	for _, key := range []string{routeScopeLimited, routeScopeMember, routeScopeEmpty} {
		assert.Equal(t, search(key, 0), search(key, 4321))
	}
}

// TestMergeAsksForIfMatchBeforeItReadsThePerson leaves the header out for a
// person the caller sees, for others, and for one that does not exist.
func TestMergeAsksForIfMatchBeforeItReadsThePerson(t *testing.T) {
	f := newPeopleScopeFixture(t)
	path := "/api/v1/people/" + itoa(f.seenPerson.id) + "/merge"
	for _, key := range []string{routeScopeAdmin, routeScopeMember} {
		for _, absorbed := range []int64{f.unseenPerson.id, f.sharedPerson.id, 987654321} {
			response := performSessionRequest(t, f.srv, http.MethodPost, path,
				[]byte(`{"absorbed_person_id":`+itoa(absorbed)+`}`), withKey(key, "Idempotency-Key", "no-tag"), false)
			assert.Equal(t, http.StatusPreconditionRequired, response.Code, response.Body.String())
			assert.Contains(t, response.Body.String(), "if_match_required")
		}
	}
}

func TestMeetingContextAnswersAlikeForHiddenAndMissingMessages(t *testing.T) {
	f := newPeopleScopeFixture(t)
	read := func(key string, message int64) (int, string) {
		return f.send(t, key, http.MethodPost, "/api/v1/meetings/context", `{"message_ids":[`+itoa(message)+`]}`)
	}
	status, body := read(routeScopeAdmin, f.unseen.message)
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Contains(t, body, "not_a_meeting")
	wantStatus, want := read(routeScopeLimited, 987654321)
	assert.Equal(t, http.StatusNotFound, wantStatus)
	status, body = read(routeScopeLimited, f.unseen.message)
	assert.Equal(t, wantStatus, status)
	assert.Equal(t, want, body)
}
