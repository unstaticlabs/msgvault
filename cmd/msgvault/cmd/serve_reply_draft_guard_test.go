package cmd

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"
	"sync"
	"testing"

	emersionimap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/gmail"
	mcpserver "go.kenn.io/msgvault/internal/mcp"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

// replyDraftRequest runs draft-reply for parentID the way the daemon route
// does, without touching t so concurrent callers can use it.
func replyDraftRequest(ctx context.Context, adapter *storeAPIAdapter, parentID int64, flags ...string) ([]api.CLIRunEvent, error) {
	args := append([]string{api.CLIRunDraftReplyCommand, strconv.FormatInt(parentID, 10)}, flags...)
	var events []api.CLIRunEvent
	err := adapter.runCLIReplyDraft(ctx, api.CLIRunRequest{Args: args}, func(event api.CLIRunEvent) error {
		events = append(events, event)
		return nil
	})
	return events, err
}

func liveManagedDraftCount(t *testing.T, st *store.Store, table string, sourceID int64) int {
	t.Helper()
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM `+table+` WHERE source_id = ? AND discarded_at IS NULL`,
	), sourceID).Scan(&count))
	return count
}

func decodeReplyDraftEvent(t *testing.T, event api.CLIRunEvent, stream string, target any) {
	t.Helper()
	require.Equal(t, stream, event.Type)
	require.NoError(t, json.Unmarshal([]byte(event.Data), target))
}

func TestGmailReplyDraftRetryReturnsTheExistingDraft(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := newGmailDraftTestFixture(t)
	events, err := f.create(t, "first reply", true)
	require.NoError(err)
	require.Len(events, 1)
	var created gmailDraftReplyOutput
	decodeReplyDraftEvent(t, events[0], cliStreamStdout, &created)

	events, err = f.create(t, "second reply", true)
	require.Error(err)
	assert.Equal("draft_exists", err.Error())
	require.Len(events, 1)
	var existing gmailDraftLifecycleOutput
	decodeReplyDraftEvent(t, events[0], cliStreamStderr, &existing)
	assert.Equal("draft_exists", existing.Status)
	assert.Equal(created.DraftID, existing.DraftID)
	assert.Equal(created.Revision, existing.Revision)
	assert.Equal(created.MessageID, existing.MessageID)
	assert.Contains(existing.NextStep, "msgvault draft-delete "+created.DraftID+" --revision 1")
	assert.Empty(existing.Content)
	assert.NotContains(events[0].Data, "first reply")
	assert.Equal(1, f.client.createCalls)
	assert.Equal(1, f.client.listCalls, "a refused retry must not reach Gmail")
	assert.Equal(1, liveManagedDraftCount(t, f.store, "gmail_drafts", f.source.ID))

	// The owner sent the draft from Gmail. Deleting it in msgvault finds it
	// gone, discards it, and frees the message for a new reply.
	f.client.getErr = &gmail.NotFoundError{Path: "/drafts/" + created.GmailDraftID}
	draft, err := f.store.GetGmailDraftContext(t.Context(), created.DraftID)
	require.NoError(err)
	_, err = f.lifecycle(t, api.CLIRunDraftDeleteCommand, draft, "")
	require.NoError(err)
	f.client.createDraft = &gmail.Draft{
		ID:      "gmail-draft-follow-up",
		Message: gmail.RawMessage{ID: "gmail-message-follow-up", ThreadID: created.ThreadID},
	}
	events, err = f.create(t, "follow-up reply", true)
	require.NoError(err)
	require.Len(events, 1)
	var followUp gmailDraftReplyOutput
	decodeReplyDraftEvent(t, events[0], cliStreamStdout, &followUp)
	assert.NotEqual(created.DraftID, followUp.DraftID)
	assert.Equal(2, f.client.createCalls)
}

func TestGmailReplyDraftConcurrentRequestsCreateOneDraft(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := newGmailDraftTestFixture(t)
	ctx := t.Context()
	inGmail, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	f.client.createHook = func() {
		close(inGmail)
		<-release
	}
	type outcome struct {
		events []api.CLIRunEvent
		err    error
	}
	first := make(chan outcome, 1)
	go func() {
		events, err := replyDraftRequest(ctx, f.adapter, f.parentID, "--from", f.source.Identifier, "--body", "first reply", "--json")
		first <- outcome{events: events, err: err}
	}()
	select {
	case <-inGmail:
	case result := <-first:
		require.FailNow("the first request returned before Gmail received it", "%v", result.err)
	}

	// The first request is still waiting on Gmail when the second arrives.
	_, err := replyDraftRequest(ctx, f.adapter, f.parentID, "--from", f.source.Identifier, "--body", "second reply", "--json")
	require.Error(err)
	assert.Equal("sync_active", err.Error())
	releaseOnce.Do(func() { close(release) })
	result := <-first
	require.NoError(result.err)
	require.Len(result.events, 1)
	var created gmailDraftReplyOutput
	decodeReplyDraftEvent(t, result.events[0], cliStreamStdout, &created)

	// Retrying the refused request finds the draft the first one created.
	f.client.createHook = nil
	events, err := replyDraftRequest(ctx, f.adapter, f.parentID, "--from", f.source.Identifier, "--body", "second reply", "--json")
	require.Error(err)
	assert.Equal("draft_exists", err.Error())
	require.Len(events, 1)
	var existing gmailDraftLifecycleOutput
	decodeReplyDraftEvent(t, events[0], cliStreamStderr, &existing)
	assert.Equal(created.DraftID, existing.DraftID)
	assert.Equal(1, f.client.createCalls)
	assert.Equal(1, liveManagedDraftCount(t, f.store, "gmail_drafts", f.source.ID))
}

func TestGmailReplyDraftIdempotencyKeyReplaysTheDraftItCreated(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := newGmailDraftTestFixture(t)
	reply := func(body, key string) ([]api.CLIRunEvent, error) {
		return replyDraftRequest(t.Context(), f.adapter, f.parentID,
			"--from", f.source.Identifier, "--body", body, "--idempotency-key", key, "--json")
	}
	events, err := reply("first reply", "reply-1")
	require.NoError(err)
	require.Len(events, 1)
	var created gmailDraftReplyOutput
	decodeReplyDraftEvent(t, events[0], cliStreamStdout, &created)
	assert.Equal(store.ReplyDraftIDForKey(f.source.ID, f.parentID, "reply-1"), created.DraftID)

	// The response was lost, and the client sends the same request again.
	events, err = reply("first reply", "reply-1")
	require.NoError(err)
	require.Len(events, 1)
	var replayed gmailDraftLifecycleOutput
	decodeReplyDraftEvent(t, events[0], cliStreamStdout, &replayed)
	assert.Equal(draftReplyStatusReplayed, replayed.Status)
	assert.Equal(created.DraftID, replayed.DraftID)
	assert.Equal(created.Revision, replayed.Revision)
	assert.Equal(1, f.client.createCalls)
	assert.Equal(1, f.client.listCalls, "a replay must not reach Gmail")

	// A different key cannot add a second reply to the same message.
	_, err = reply("other reply", "reply-2")
	require.Error(err)
	assert.Equal("draft_exists", err.Error())

	// Once the draft is deleted, its key does not create it again.
	f.client.getDraft = &gmail.Draft{
		ID: created.GmailDraftID,
		Message: gmail.RawMessage{
			ID: created.GmailMessageID, ThreadID: created.ThreadID,
			Raw: gmailDraftTestRaw("first reply", "gmail-created@example.test"),
		},
	}
	draft, err := f.store.GetGmailDraftContext(t.Context(), created.DraftID)
	require.NoError(err)
	_, err = f.lifecycle(t, api.CLIRunDraftDeleteCommand, draft, "")
	require.NoError(err)
	events, err = reply("first reply", "reply-1")
	require.Error(err)
	assert.Equal("draft_discarded", err.Error())
	require.Len(events, 1)
	var discarded gmailDraftLifecycleOutput
	decodeReplyDraftEvent(t, events[0], cliStreamStderr, &discarded)
	assert.Equal("discarded", discarded.Lifecycle)

	f.client.createDraft = &gmail.Draft{
		ID:      "gmail-draft-second",
		Message: gmail.RawMessage{ID: "gmail-message-second", ThreadID: created.ThreadID},
	}
	events, err = reply("new reply", "reply-3")
	require.NoError(err)
	require.Len(events, 1)
	var second gmailDraftReplyOutput
	decodeReplyDraftEvent(t, events[0], cliStreamStdout, &second)
	assert.Equal(gmailDraftStatusCreated, second.Status)
	assert.Equal(2, f.client.createCalls)
}

func TestGmailReplyDraftKeepsAnEditMadeInGmail(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := newGmailDraftTestFixture(t)
	events, err := f.create(t, "agent reply", true)
	require.NoError(err)
	require.Len(events, 1)
	var created gmailDraftReplyOutput
	decodeReplyDraftEvent(t, events[0], cliStreamStdout, &created)

	// The owner rewrites the draft in Gmail, which keeps the draft ID and
	// replaces its message. Sync archives the new message before the next pass.
	edited := gmailDraftTestRaw("rewritten in Gmail", "gmail-edited@example.test")
	f.client.getDraft = &gmail.Draft{
		ID:      created.GmailDraftID,
		Message: gmail.RawMessage{ID: "gmail-message-edited", ThreadID: created.ThreadID, Raw: edited},
	}
	_, err = f.store.PersistMessage(&store.MessagePersistData{
		Message: &store.Message{
			SourceID: f.source.ID, SourceMessageID: "gmail-message-edited",
			ConversationID: f.conversationID, MessageType: store.MessageTypeEmail,
		},
		BodyText: sql.NullString{String: "rewritten in Gmail", Valid: true}, RawMIME: edited,
		LabelRefs: []store.MessageLabelRef{{SourceLabelID: "DRAFT", Info: store.LabelInfo{Name: "DRAFT", Type: "system"}}},
	})
	require.NoError(err)

	// Another agent pass is refused instead of writing a second draft.
	events, err = f.create(t, "second agent reply", true)
	require.Error(err)
	assert.Equal("draft_exists", err.Error())
	require.Len(events, 1)
	var existing gmailDraftLifecycleOutput
	decodeReplyDraftEvent(t, events[0], cliStreamStderr, &existing)
	assert.Equal(created.DraftID, existing.DraftID)

	// Editing at the reported revision adopts Gmail's version instead of
	// replacing it.
	draft, err := f.store.GetGmailDraftContext(t.Context(), existing.DraftID)
	require.NoError(err)
	_, err = f.lifecycle(t, api.CLIRunDraftEditCommand, draft, "second agent reply")
	require.Error(err)
	assert.Equal("changed_externally", err.Error())
	assert.Zero(f.client.updateCalls)
	adopted, err := f.store.GetGmailDraftContext(t.Context(), existing.DraftID)
	require.NoError(err)
	assert.Equal(int64(2), adopted.Revision)
	body, _, err := f.store.GetMessageBodyAndRawContext(t.Context(), adopted.CurrentMessageID)
	require.NoError(err)
	assert.Contains(body, "rewritten in Gmail")

	// The adopted draft still answers the parent.
	_, err = f.create(t, "third agent reply", true)
	require.Error(err)
	assert.Equal("draft_exists", err.Error())
	assert.Equal(1, f.client.createCalls)
	assert.Equal(1, liveManagedDraftCount(t, f.store, "gmail_drafts", f.source.ID))
}

func TestDraftReplyRetryReturnsTheExistingIMAPDraft(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	fixture := newDraftReplyFixture(t)
	adapter := fixture.grantedAdapter()
	events, err := fixture.run(t, adapter, "--body", "first reply", "--json")
	require.NoError(err)
	require.Len(events, 1)
	var created draftReplyOutput
	decodeReplyDraftEvent(t, events[0], cliStreamStdout, &created)

	events, err = fixture.run(t, adapter, "--body", "second reply", "--json")
	require.Error(err)
	assert.Equal("draft_exists", err.Error())
	require.Len(events, 1)
	var existing draftLifecycleOutput
	decodeReplyDraftEvent(t, events[0], cliStreamStderr, &existing)
	assert.Equal("draft_exists", existing.Status)
	assert.Equal(created.DraftID, existing.DraftID)
	assert.Equal(created.Revision, existing.Revision)
	assert.Equal(created.UID, existing.Receipt.UID)
	assert.Empty(existing.Content)
	assert.NotContains(events[0].Data, "first reply")
	assert.Equal(uint32(1), reviewDraftMailboxCount(t, fixture.config.Addr()))
}

func TestDraftReplyConcurrentIMAPRequestsCreateOneDraft(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	fixture := newDraftReplyFixture(t)
	adapter := fixture.grantedAdapter()
	ctx := t.Context()
	const requests = 6
	start := make(chan struct{})
	results := make(chan error, requests)
	for i := range requests {
		go func() {
			<-start
			_, err := replyDraftRequest(ctx, adapter, fixture.parentID,
				"--from", testutil.IMAPTestUsername, "--body", fmt.Sprintf("reply %d", i), "--json")
			results <- err
		}()
	}
	close(start)
	created := 0
	for range requests {
		err := <-results
		if err == nil {
			created++
			continue
		}
		assert.Contains([]string{"sync_active", "draft_exists"}, err.Error())
	}
	assert.Equal(1, created)
	assert.Equal(uint32(1), reviewDraftMailboxCount(t, fixture.config.Addr()))
	require.Equal(1, liveManagedDraftCount(t, fixture.store, "imap_drafts", fixture.source.ID))
}

func TestDraftReplyIdempotencyKeyReplaysTheIMAPDraft(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	fixture := newDraftReplyFixture(t)
	adapter := fixture.grantedAdapter()
	events, err := fixture.run(t, adapter, "--body", "first reply", "--idempotency-key", "reply-1", "--json")
	require.NoError(err)
	require.Len(events, 1)
	var created draftReplyOutput
	decodeReplyDraftEvent(t, events[0], cliStreamStdout, &created)
	assert.Equal(store.ReplyDraftIDForKey(fixture.source.ID, fixture.parentID, "reply-1"), created.DraftID)

	events, err = fixture.run(t, adapter, "--body", "first reply", "--idempotency-key=reply-1", "--json")
	require.NoError(err)
	require.Len(events, 1)
	var replayed draftLifecycleOutput
	decodeReplyDraftEvent(t, events[0], cliStreamStdout, &replayed)
	assert.Equal(draftReplyStatusReplayed, replayed.Status)
	assert.Equal(created.DraftID, replayed.DraftID)
	assert.Equal(created.UID, replayed.Receipt.UID)
	assert.Equal(uint32(1), reviewDraftMailboxCount(t, fixture.config.Addr()))
}

func TestDraftReplyIMAPDraftRemovedElsewhereStopsBlocking(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	fixture := newDraftReplyFixture(t)
	adapter := fixture.grantedAdapter()
	events, err := fixture.run(t, adapter, "--body", "first reply", "--json")
	require.NoError(err)
	require.Len(events, 1)
	var created draftReplyOutput
	decodeReplyDraftEvent(t, events[0], cliStreamStdout, &created)

	// Another mail client sends or deletes the draft, and sync sees its UID
	// vanish. Msgvault can neither edit nor delete that draft any more.
	reviewStoreFlagsForLifecycle(t, fixture.config.Addr(), created.UID, emersionimap.StoreFlagsAdd, emersionimap.FlagDeleted)
	expungeDraftMailbox(t, fixture.config.Addr())
	require.NoError(fixture.store.ApplyIMAPMailboxDeltas(fixture.source.ID, []store.IMAPMailboxDelta{{
		Mailbox:      "Drafts",
		State:        store.IMAPFolderState{Mailbox: "Drafts", UIDValidity: created.UIDValidity, UIDNext: created.UID + 1},
		VanishedUIDs: []uint32{created.UID},
	}}))

	events, err = fixture.run(t, adapter, "--body", "new reply", "--json")
	require.NoError(err)
	require.Len(events, 1)
	var second draftReplyOutput
	decodeReplyDraftEvent(t, events[0], cliStreamStdout, &second)
	assert.NotEqual(created.DraftID, second.DraftID)
	assert.Equal(uint32(1), reviewDraftMailboxCount(t, fixture.config.Addr()))
}

func expungeDraftMailbox(t *testing.T, addr string) {
	t.Helper()
	client, err := imapclient.DialInsecure(addr, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	require.NoError(t, client.Login(testutil.IMAPTestUsername, testutil.IMAPTestPassword).Wait())
	_, err = client.Select("Drafts", nil).Wait()
	require.NoError(t, err)
	require.NoError(t, client.Expunge().Close())
}

func TestMCPDraftReplyReplaysAKeyAndRefusesASecondDraft(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	fixture := newDraftReplyFixture(t)
	server := mcpDraftTestDaemon(t, fixture.grantedAdapter(), nil)
	ctx := withStoreResolverConfig(t, &config.Config{
		HomeDir: t.TempDir(), Data: config.DataConfig{DataDir: t.TempDir()},
		Remote: config.RemoteConfig{URL: server.URL, APIKey: "owner-test-key", AllowInsecure: true},
	})
	session := mcpDraftTestSession(ctx, t)
	call := func(arguments map[string]any) *sdkmcp.CallToolResult {
		result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: mcpserver.ToolDraftReply, Arguments: arguments})
		require.NoError(err)
		return result
	}
	keyed := map[string]any{
		"message_id": fixture.parentID, "from": testutil.IMAPTestUsername,
		"body": "reply body", "idempotency_key": "mcp-retry-1",
	}
	result := call(keyed)
	require.False(result.IsError)
	created, ok := result.StructuredContent.(map[string]any)
	require.True(ok)
	assert.Equal(draftReplyStatusCreated, created["status"])
	draftID := store.ReplyDraftIDForKey(fixture.source.ID, fixture.parentID, "mcp-retry-1")
	assert.Equal(draftID, created["draft_id"])

	result = call(keyed)
	require.False(result.IsError)
	replayed, ok := result.StructuredContent.(map[string]any)
	require.True(ok)
	assert.Equal(draftReplyStatusReplayed, replayed["status"])
	assert.Equal(draftID, replayed["draft_id"])

	result = call(map[string]any{"message_id": fixture.parentID, "from": testutil.IMAPTestUsername, "body": "another reply"})
	require.True(result.IsError)
	text := mcpDraftResultText(t, result)
	assert.Contains(text, "draft_exists")
	assert.Contains(text, draftID)
	assert.Equal(uint32(1), reviewDraftMailboxCount(t, fixture.config.Addr()))
}
