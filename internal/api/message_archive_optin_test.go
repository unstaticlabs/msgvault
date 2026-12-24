package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/apiprotocol"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/emailtags"
)

type archiveOptInStore struct {
	*mockStore

	calls int
}

func (s *archiveOptInStore) ArchiveMessage(_ context.Context, id int64, change emailtags.ArchiveChange, _ *agentgrant.Grant, _ func(context.Context) (func(), error)) (*emailtags.ArchiveResult, error) {
	s.calls++
	return &emailtags.ArchiveResult{MessageID: id, Archived: *change.Archived, DryRun: change.DryRun}, nil
}

// archive_message changes the live mailbox at the provider, so the daemon needs
// the same opt-in as the inbox archive, whoever holds the key.
func TestMessageArchiveNeedsTheDaemonOptIn(t *testing.T) {
	for _, tc := range []struct {
		name    string
		enabled bool
		body    string
		want    int
	}{
		{"disabled", false, `{"archived":true}`, http.StatusForbidden},
		{"disabled preview", false, `{"archived":true,"dry_run":true}`, http.StatusForbidden},
		{"enabled", true, `{"archived":true}`, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{Server: config.ServerConfig{APIKey: "admin-optin-key"}}
			cfg.InboxArchive.RemoteEnabled = tc.enabled
			backend := &archiveOptInStore{mockStore: &mockStore{}}
			srv := NewServerWithOptions(ServerOptions{Config: cfg, Store: backend, Logger: testLogger()})
			t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) })
			response := performSessionRequest(t, srv, http.MethodPost, "/api/v1/messages/7/archive", []byte(tc.body), withKey("admin-optin-key"), false)
			assert.Equal(t, tc.want, response.Code, response.Body.String())
			if tc.enabled {
				assert.Equal(t, 1, backend.calls)
			} else {
				assert.Zero(t, backend.calls, "the provider adapter must not run")
				assert.Contains(t, response.Body.String(), "mailbox_writes_disabled")
			}
		})
	}
}

// A delegated message.archive grant is not the daemon's consent: with the
// opt-in off the call is refused before the provider adapter runs.
func TestDelegatedMessageArchiveGrantNeedsTheDaemonOptIn(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		cfg := &config.Config{Server: config.ServerConfig{APIKey: "owner-optin-key", AgentAccess: true}}
		cfg.InboxArchive.RemoteEnabled = enabled
		backend := &archiveOptInStore{mockStore: &mockStore{}}
		srv := NewServerWithOptions(ServerOptions{Config: cfg, Store: backend, Logger: testLogger()})
		t.Cleanup(srv.agentGrants.Close)
		t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) })
		_, secret, _, err := srv.agentGrants.Issue("archiver", []agentgrant.Permission{agentgrant.PermissionMessageArchive}, []agentgrant.SourceRef{{ID: 1, Type: "gmail", Identifier: "owner@example.test"}}, time.Time{})
		require.NoError(t, err)
		request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/messages/7/archive", strings.NewReader(`{"archived":true}`))
		request.Header.Set(apiprotocol.AgentTokenHeader, secret)
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		srv.Router().ServeHTTP(response, request)
		if enabled {
			assert.Equal(t, http.StatusOK, response.Code, response.Body.String())
			assert.Equal(t, 1, backend.calls)
			continue
		}
		assert.Equal(t, http.StatusForbidden, response.Code, response.Body.String())
		assert.Contains(t, response.Body.String(), "mailbox_writes_disabled")
		assert.Zero(t, backend.calls, "the provider adapter must not run")
	}
}
