package cmd

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

// draftReplyScopeAlias is a second confirmed identity of the fixture's source.
const draftReplyScopeAlias = "alias@example.com"

func delegatedReplyDraftRequest(
	ctx context.Context, adapter *storeAPIAdapter, grant *agentgrant.Grant, parentID int64, flags ...string,
) ([]api.CLIRunEvent, error) {
	args := append([]string{api.CLIRunDraftReplyCommand, strconv.FormatInt(parentID, 10)}, flags...)
	var events []api.CLIRunEvent
	err := adapter.runCLIReplyDraft(ctx, api.CLIRunRequest{Args: args, Grant: grant}, func(event api.CLIRunEvent) error {
		events = append(events, event)
		return nil
	})
	return events, err
}

// A delegated agent learns the ID and revision of an existing reply draft only
// when draft-get would show it that draft. The refusal itself still comes, so
// the message keeps one reply draft.
func TestDraftReplyExistingDraftStaysWithinTheGrant(t *testing.T) {
	fixture := newDraftReplyFixture(t)
	require.NoError(t, fixture.store.AddAccountIdentity(fixture.source.ID, draftReplyScopeAlias, "manual"))
	adapter := fixture.grantedAdapter()
	ctx := t.Context()
	events, err := replyDraftRequest(ctx, adapter, fixture.parentID,
		"--from", testutil.IMAPTestUsername, "--body", "owner reply", "--idempotency-key", "shared-key", "--json")
	require.NoError(t, err)
	require.Len(t, events, 1)
	var created draftReplyOutput
	decodeReplyDraftEvent(t, events[0], cliStreamStdout, &created)

	grantFor := func(senders, incoming []string) *agentgrant.Grant {
		return &agentgrant.Grant{
			ID:          "reply-scope-grant",
			Permissions: []agentgrant.Permission{agentgrant.PermissionDraftCreate},
			Sources: []agentgrant.SourceRef{{
				ID: fixture.source.ID, Type: fixture.source.SourceType, Identifier: fixture.source.Identifier,
				SenderKeys: senders, IncomingSenderKeys: incoming,
			}},
		}
	}
	for _, tc := range []struct {
		name    string
		from    string
		grant   *agentgrant.Grant
		visible bool
	}{
		{"same sender", testutil.IMAPTestUsername, grantFor([]string{testutil.IMAPTestUsername}, nil), true},
		{"other sender", draftReplyScopeAlias, grantFor([]string{draftReplyScopeAlias}, nil), false},
		{"limited incoming senders", testutil.IMAPTestUsername, grantFor([]string{testutil.IMAPTestUsername}, []string{"sender@example.com"}), false},
	} {
		for _, key := range []string{"", "shared-key"} {
			t.Run(tc.name+" key="+key, func(t *testing.T) {
				assert := assert.New(t)
				_, getErr := adapterDraftGet(t, adapter, tc.grant, created.DraftID)
				assert.Equal(tc.visible, getErr == nil, "draft-get sets the rule")

				flags := []string{"--from", tc.from, "--body", "agent reply", "--json"}
				if key != "" {
					flags = append(flags, "--idempotency-key", key)
				}
				events, err := delegatedReplyDraftRequest(t.Context(), adapter, tc.grant, fixture.parentID, flags...)
				if tc.visible {
					require.Len(t, events, 1)
					assert.Contains(events[0].Data, created.DraftID)
					if key != "" {
						require.NoError(t, err)
						return
					}
				} else {
					assert.Empty(events, "the grant cannot read this draft")
				}
				require.Error(t, err)
				assert.Equal("draft_exists", err.Error())
				if tc.visible {
					assert.Contains(events[0].Data, "msgvault draft-delete "+created.DraftID)
				}
			})
		}
	}
	assert.Equal(t, uint32(1), reviewDraftMailboxCount(t, fixture.config.Addr()))
}

func adapterDraftGet(t *testing.T, adapter *storeAPIAdapter, grant *agentgrant.Grant, draftID string) ([]api.CLIRunEvent, error) {
	t.Helper()
	var events []api.CLIRunEvent
	err := adapter.runCLIDraftLifecycle(t.Context(), api.CLIRunRequest{
		Args: []string{api.CLIRunDraftGetCommand, draftID, "--json"}, Grant: grant,
	}, func(event api.CLIRunEvent) error {
		events = append(events, event)
		return nil
	})
	return events, err
}

// A caller that cannot see the source gets the same answer whether or not a
// reply draft exists there, with and without the key that created it.
func TestDraftReplyHidesDraftsOfSourcesTheCallerCannotSee(t *testing.T) {
	fixture := newDraftReplyFixture(t)
	st, adapter := fixture.store, fixture.grantedAdapter()
	visible, err := st.GetOrCreateSource("imap", "imap://visible@example.com")
	require.NoError(t, err)

	cfg := &config.Config{
		HomeDir: t.TempDir(), Data: config.DataConfig{DataDir: t.TempDir()},
		Server: config.ServerConfig{APIKey: "server-key-value"},
		Auth: config.AuthConfig{APIKeys: []config.APIKeyConfig{
			{Name: "viewer", Key: "limited-viewer-value", Role: "viewer", User: "viewer@users.example.test"},
			{Name: "member", Key: "limited-member-value", Role: "member", User: "member@users.example.test"},
		}},
	}
	for _, role := range []string{"viewer", "member"} {
		user, err := st.RecordUserLogin(t.Context(), store.UserLogin{
			Issuer: "https://idp.example.test", Subject: role, Email: role + "@users.example.test", Role: role,
		})
		require.NoError(t, err)
		require.NoError(t, st.SetUserSources(t.Context(), user.ID, []int64{visible.ID}))
	}
	daemon := api.NewServerWithOptions(api.ServerOptions{
		Config: cfg, Store: adapter, UserStore: st, Logger: slog.New(slog.DiscardHandler),
	})
	t.Cleanup(func() { require.NoError(t, daemon.Shutdown(context.WithoutCancel(t.Context()))) })

	userAnswer := func(key string) string {
		body := `{"args":["draft-reply","` + strconv.FormatInt(fixture.parentID, 10) +
			`","--body","probe","--idempotency-key","shared-key","--json"]}`
		request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/run", strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Authorization", "Bearer "+key)
		response := httptest.NewRecorder()
		daemon.Router().ServeHTTP(response, request)
		assert.Equal(t, http.StatusForbidden, response.Code, key)
		return response.Body.String()
	}
	outside := &agentgrant.Grant{
		ID:          "outside-grant",
		Permissions: []agentgrant.Permission{agentgrant.PermissionDraftCreate},
		Sources: []agentgrant.SourceRef{{
			ID: visible.ID, Type: visible.SourceType, Identifier: visible.Identifier,
			SenderKeys: []string{testutil.IMAPTestUsername},
		}},
	}
	answers := func() []string {
		out := []string{userAnswer("limited-viewer-value"), userAnswer("limited-member-value")}
		for _, extra := range [][]string{
			nil,
			{"--idempotency-key", "shared-key"},
			{"--source-id", strconv.FormatInt(fixture.source.ID, 10)},
			{"--account", fixture.source.Identifier},
		} {
			events, err := delegatedReplyDraftRequest(t.Context(), adapter, outside, fixture.parentID,
				append([]string{"--from", testutil.IMAPTestUsername, "--body", "probe", "--json"}, extra...)...)
			require.Error(t, err)
			assert.Equal(t, "not_permitted", err.Error())
			assert.Empty(t, events)
			out = append(out, err.Error())
		}
		return out
	}

	before := answers()
	_, err = replyDraftRequest(t.Context(), adapter, fixture.parentID,
		"--from", testutil.IMAPTestUsername, "--body", "owner reply", "--idempotency-key", "shared-key", "--json")
	require.NoError(t, err)
	assert.Equal(t, before, answers(), "a reply draft must not change the answer")
	assert.Equal(t, uint32(1), reviewDraftMailboxCount(t, fixture.config.Addr()))
}
