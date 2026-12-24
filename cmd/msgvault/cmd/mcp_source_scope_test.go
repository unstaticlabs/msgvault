package cmd

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	mcpserver "go.kenn.io/msgvault/internal/mcp"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
)

type bearerRoundTripper struct{ key string }

func (b bearerRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.key)
	return http.DefaultTransport.RoundTrip(r)
}

// The standalone sidecar calls the daemon with its own administrator key, so
// what an inbound key may read depends on what the sidecar passes on.
func TestMCPSidecarKeepsCallersWithinTheirSources(t *testing.T) {
	requirements := require.New(t)
	previousCheck := remoteAPISchemaCheckEnabled
	remoteAPISchemaCheckEnabled = true
	t.Cleanup(func() { remoteAPISchemaCheckEnabled = previousCheck })

	home := t.TempDir()
	dbPath := filepath.Join(home, "msgvault.db")
	st, err := store.Open(dbPath)
	requirements.NoError(err)
	t.Cleanup(func() { requirements.NoError(st.Close()) })
	requirements.NoError(st.InitSchema())

	var attachmentID int64
	cfg := &config.Config{
		HomeDir: home, Data: config.DataConfig{DataDir: home},
		Auth: config.AuthConfig{APIKeys: []config.APIKeyConfig{
			{Name: "sidecar", Key: "sidecar-key-value", Role: "admin", OnBehalfOf: true},
			{Name: "unbound-viewer", Key: "unbound-viewer-value", Role: "viewer"},
			{Name: "unbound-member", Key: "unbound-member-value", Role: "member"},
			{Name: "owner-viewer", Key: "owner-viewer-value", Role: "viewer", User: "owner@users.example.test"},
			{Name: "owner-admin", Key: "owner-admin-value", Role: "admin", User: "owner@users.example.test"},
		}},
		Server: config.ServerConfig{APIKey: "server-key-value"},
	}
	for _, account := range []string{"one@example.test", "two@example.test"} {
		source, err := st.GetOrCreateSource("gmail", account)
		requirements.NoError(err)
		conversation, err := st.EnsureConversation(t.Context(), source.ID, account+"-thread", "Synthetic")
		requirements.NoError(err)
		message, err := st.UpsertMessageContext(t.Context(), &store.Message{
			SourceID: source.ID, ConversationID: conversation, SourceMessageID: account + "-m", MessageType: "email",
		})
		requirements.NoError(err)
		writeSyntheticAttachment(t, st, cfg, message, account)
		requirements.NoError(st.DB().QueryRowContext(t.Context(),
			`SELECT id FROM attachments WHERE message_id = ?`, message).Scan(&attachmentID))
	}
	// An administrator needs no bound source.
	_, err = st.RecordUserLogin(t.Context(), store.UserLogin{
		Issuer: "https://idp.example.test", Subject: "owner", Email: "owner@users.example.test", Role: "admin",
	})
	requirements.NoError(err)

	daemon := api.NewServerWithOptions(api.ServerOptions{
		Config: cfg, Store: &storeAPIAdapter{store: st}, UserStore: st,
		Engine: query.NewEngine(st.DB(), false), Logger: slog.New(slog.DiscardHandler),
	})
	t.Cleanup(func() { requirements.NoError(daemon.Shutdown(context.WithoutCancel(t.Context()))) })
	daemonServer := httptest.NewServer(daemon.Router())
	t.Cleanup(daemonServer.Close)

	for _, daemonKey := range []string{"sidecar-key-value", "server-key-value"} {
		t.Run(daemonKey, func(t *testing.T) {
			requirements := require.New(t)
			client, err := daemonclient.New(daemonclient.Config{URL: daemonServer.URL, APIKey: daemonKey, AllowInsecure: true})
			requirements.NoError(err)
			t.Cleanup(func() { _ = client.Close() })
			handler, closeHandler := mcpserver.NewHTTPHandler(mcpserver.ServeOptions{
				Engine: daemonclient.NewEngineAdapter(client), AttachmentReader: client,
			}, mcpserver.HTTPOptions{APIKey: "server-key-value", Keys: mcpNamedKeys(cfg)})
			t.Cleanup(closeHandler)
			sidecar := httptest.NewServer(handler)
			t.Cleanup(sidecar.Close)

			call := func(t *testing.T, key, tool string, args map[string]any) string {
				t.Helper()
				sdk := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "test", Version: "1"}, nil)
				session, err := sdk.Connect(t.Context(), &sdkmcp.StreamableClientTransport{
					Endpoint:   sidecar.URL + "/mcp",
					HTTPClient: &http.Client{Transport: bearerRoundTripper{key}},
				}, nil)
				require.NoError(t, err)
				defer func() { _ = session.Close() }()
				result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: tool, Arguments: args})
				require.NoError(t, err)
				result.Meta = nil
				data, err := json.Marshal(result)
				require.NoError(t, err)
				return string(data)
			}

			// The sidecar is shared by every caller; only the administrators
			// go first, so anything it keeps is there for the others to hit.
			chunk := map[string]any{"attachment_id": attachmentID, "length": 4}
			// Only an on_behalf_of daemon key may act for a bound user.
			var owners []string
			if daemonKey == "sidecar-key-value" {
				owners = []string{"owner-viewer-value", "owner-admin-value"}
			} else {
				call(t, "server-key-value", mcpserver.ToolGetAttachment, chunk)
			}
			for _, key := range owners {
				listed := call(t, key, mcpserver.ToolListMessages, nil)
				assert.Contains(t, listed, "one@example.test-m", "%s: an administrator's key reads the whole archive", key)
				assert.Contains(t, listed, "two@example.test-m", "%s: an administrator's key reads the whole archive", key)
				assert.NotContains(t, call(t, key, mcpserver.ToolGetAttachment, chunk), `"isError":true`, key)
			}
			for _, key := range []string{"unbound-viewer-value", "unbound-member-value"} {
				listed := call(t, key, mcpserver.ToolListMessages, nil)
				assert.NotContains(t, listed, "example.test-m", "%s: a key bound to no user sees no source", key)
				assert.Contains(t, call(t, key, mcpserver.ToolGetAttachment, chunk), `"isError":true`,
					"%s: nor what another caller downloaded", key)
			}
		})
	}
}

func TestCLICacheStatsTotalsStayWithUnlimitedCallers(t *testing.T) {
	requirements := require.New(t)
	home := t.TempDir()
	cfg := &config.Config{
		HomeDir: home, Data: config.DataConfig{DataDir: home},
		Server: config.ServerConfig{APIKey: "server-key-value"},
		Auth: config.AuthConfig{APIKeys: []config.APIKeyConfig{
			{Name: "unbound-viewer", Key: "unbound-viewer-value", Role: "viewer"},
		}},
	}
	dbPath := filepath.Join(home, "msgvault.db")
	st, err := store.Open(dbPath)
	requirements.NoError(err)
	t.Cleanup(func() { requirements.NoError(st.Close()) })
	requirements.NoError(st.InitSchema())
	source, err := st.GetOrCreateSource("gmail", "one@example.test")
	requirements.NoError(err)
	conversation, err := st.EnsureConversation(t.Context(), source.ID, "thread", "Synthetic")
	requirements.NoError(err)
	_, err = st.UpsertMessageContext(t.Context(), &store.Message{
		SourceID: source.ID, ConversationID: conversation, SourceMessageID: "m1", MessageType: "email",
		SentAt: sql.NullTime{Time: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC), Valid: true},
	})
	requirements.NoError(err)
	_, err = buildCache(t.Context(), dbPath, cfg.AnalyticsDir(), true)
	requirements.NoError(err)

	daemon := api.NewServerWithOptions(api.ServerOptions{
		Config: cfg, Store: &storeAPIAdapter{store: st}, UserStore: st, Logger: slog.New(slog.DiscardHandler),
	})
	t.Cleanup(func() { requirements.NoError(daemon.Shutdown(context.WithoutCancel(t.Context()))) })
	for key, total := range map[string]bool{"server-key-value": true, "unbound-viewer-value": false} {
		request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/cli/cache-stats", nil)
		request.Header.Set("Authorization", "Bearer "+key)
		response := httptest.NewRecorder()
		daemon.Router().ServeHTTP(response, request)
		requirements.Equal(http.StatusOK, response.Code, response.Body.String())
		assert.Contains(t, response.Body.String(), `"status":"ready"`, key)
		if total {
			assert.Contains(t, response.Body.String(), `"total_messages":1`, key)
		} else {
			assert.NotContains(t, response.Body.String(), "total_messages", key)
		}
	}
}

func writeSyntheticAttachment(t *testing.T, st *store.Store, cfg *config.Config, message int64, content string) {
	t.Helper()
	sum := sha256.Sum256([]byte(content))
	hash := hex.EncodeToString(sum[:])
	path := filepath.Join(cfg.AttachmentsDir(), hash[:2], hash)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	require.NoError(t, st.UpsertAttachment(t.Context(), message, "note.txt", "text/plain", hash[:2]+"/"+hash, hash, len(content)))
}

// The people, organization, and operation tools read through the daemon, so a
// caller bound to one source gets the people that source alone mentions.
func TestMCPPeopleToolsKeepCallersWithinTheirSources(t *testing.T) {
	requirements := require.New(t)
	home := t.TempDir()
	st, err := store.Open(filepath.Join(home, "msgvault.db"))
	requirements.NoError(err)
	t.Cleanup(func() { requirements.NoError(st.Close()) })
	requirements.NoError(st.InitSchema())
	cfg := config.NewDefaultConfig()
	cfg.HomeDir, cfg.Data.DataDir = home, home
	cfg.Server.APIKey = "server-key-value"
	cfg.Auth.APIKeys = []config.APIKeyConfig{
		{Name: "sidecar", Key: "sidecar-key-value", Role: "admin", OnBehalfOf: true},
		{Name: "limited", Key: "limited-key-value", Role: "viewer", User: "limited@users.example.test"},
		{Name: "owner", Key: "owner-key-value", Role: "admin", User: "owner@users.example.test"},
	}

	people := map[string]*store.Person{}
	sources := map[string]int64{}
	for _, marker := range []string{"SEEN", "UNSEEN"} {
		source, err := st.GetOrCreateSource("gmail", marker+"@example.test")
		requirements.NoError(err)
		sources[marker] = source.ID
		conversation, err := st.EnsureConversation(t.Context(), source.ID, marker, "Synthetic")
		requirements.NoError(err)
		participant, err := st.EnsureParticipant(marker+"@people.example.test", marker+"NAME", "people.example.test")
		requirements.NoError(err)
		_, err = st.UpsertMessageContext(t.Context(), &store.Message{
			SourceID: source.ID, ConversationID: conversation, SourceMessageID: marker + "-m", MessageType: "email",
			SenderID: sql.NullInt64{Int64: participant, Valid: true},
		})
		requirements.NoError(err)
		person, _, err := st.CreatePersonFromParticipantWithDisplayNameContext(t.Context(), participant, new(marker+"NAME"))
		requirements.NoError(err)
		people[marker] = person
		organization, err := st.CreateOrganizationContext(t.Context(), store.OrganizationInput{
			Name: marker + "ORG", Kind: store.OrganizationKindCompany,
		})
		requirements.NoError(err)
		_, err = st.AddEmploymentContext(t.Context(), store.EmploymentInput{
			PersonID: person.ID, OrganizationID: organization.ID, Source: store.ProvenanceUser,
		})
		requirements.NoError(err)
	}
	for email, role := range map[string]string{"limited@users.example.test": "viewer", "owner@users.example.test": "admin"} {
		user, err := st.RecordUserLogin(t.Context(), store.UserLogin{
			Issuer: "https://idp.example.test", Subject: email, Email: email, Role: role,
		})
		requirements.NoError(err)
		if role == "viewer" {
			requirements.NoError(st.SetUserSources(t.Context(), user.ID, []int64{sources["SEEN"]}))
		}
	}

	daemon := api.NewServerWithOptions(api.ServerOptions{
		Config: cfg, Store: &storeAPIAdapter{store: st}, UserStore: st, OperationHistoryReader: st,
		Engine: query.NewEngine(st.DB(), false), Logger: slog.New(slog.DiscardHandler),
	})
	t.Cleanup(func() { requirements.NoError(daemon.Shutdown(context.WithoutCancel(t.Context()))) })
	daemonServer := httptest.NewServer(daemon.Router())
	t.Cleanup(daemonServer.Close)
	client, err := daemonclient.New(daemonclient.Config{URL: daemonServer.URL, APIKey: "sidecar-key-value", AllowInsecure: true})
	requirements.NoError(err)
	t.Cleanup(func() { _ = client.Close() })
	handler, closeHandler := mcpserver.NewHTTPHandler(
		daemonMCPServeOptions(t.Context(), client, &invocation{cfg: cfg}),
		mcpserver.HTTPOptions{APIKey: "server-key-value", Keys: mcpNamedKeys(cfg)})
	t.Cleanup(closeHandler)
	sidecar := httptest.NewServer(handler)
	t.Cleanup(sidecar.Close)

	call := func(t *testing.T, key, tool string, args map[string]any) string {
		t.Helper()
		sdk := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "test", Version: "1"}, nil)
		session, err := sdk.Connect(t.Context(), &sdkmcp.StreamableClientTransport{
			Endpoint: sidecar.URL + "/mcp", HTTPClient: &http.Client{Transport: bearerRoundTripper{key}},
		}, nil)
		require.NoError(t, err)
		defer func() { _ = session.Close() }()
		result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: tool, Arguments: args})
		require.NoError(t, err)
		result.Meta = nil
		data, err := json.Marshal(result)
		require.NoError(t, err)
		return string(data)
	}

	for tool, args := range map[string]map[string]any{
		mcpserver.ToolListDirectoryPeople:   {},
		mcpserver.ToolFindContactCandidates: {"query": "NAME"},
		mcpserver.ToolListOrganizations:     {},
	} {
		t.Run(tool, func(t *testing.T) {
			assert.Contains(t, call(t, "owner-key-value", tool, args), "UNSEEN", "administrator")
			limited := call(t, "limited-key-value", tool, args)
			assert.Contains(t, limited, "SEEN")
			assert.NotContains(t, limited, "UNSEEN")
		})
	}
	for tool, argument := range map[string]func(*store.Person) map[string]any{
		mcpserver.ToolExplainPersonTier:        func(p *store.Person) map[string]any { return map[string]any{"person_id": p.ID} },
		mcpserver.ToolGetPersonMessagingRoutes: func(p *store.Person) map[string]any { return map[string]any{"person_uid": p.VCardUID} },
	} {
		t.Run(tool, func(t *testing.T) {
			assert.NotContains(t, call(t, "owner-key-value", tool, argument(people["UNSEEN"])), `"isError":true`, "administrator")
			assert.NotContains(t, call(t, "limited-key-value", tool, argument(people["SEEN"])), `"isError":true`)
			refused := call(t, "limited-key-value", tool, argument(people["UNSEEN"]))
			assert.Contains(t, refused, `"isError":true`)
			assert.NotContains(t, refused, "UNSEEN")
		})
	}

	// The identities of a person come from the production store adapter.
	for key, want := range map[string]int{"server-key-value": http.StatusOK, "limited-key-value": http.StatusNotFound} {
		request := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
			fmt.Sprintf("/api/v1/people/%d/identities", people["UNSEEN"].ID), nil)
		request.Header.Set("Authorization", "Bearer "+key)
		response := httptest.NewRecorder()
		daemon.Router().ServeHTTP(response, request)
		assert.Equal(t, want, response.Code, "%s: %s", key, response.Body.String())
	}
}
