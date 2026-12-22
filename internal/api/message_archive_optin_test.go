package api

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/agentgrant"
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
