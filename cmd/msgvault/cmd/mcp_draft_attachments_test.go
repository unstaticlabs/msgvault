package cmd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	emersionimap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/gmail"
	imaplib "go.kenn.io/msgvault/internal/imap"
	mcpserver "go.kenn.io/msgvault/internal/mcp"
	msgmime "go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

// memoryGmailDraftClient keeps drafts as Gmail does: a stable draft ID over a
// message that every write replaces.
type memoryGmailDraftClient struct {
	drafts  map[string]*gmail.Draft
	writes  int
	next    int
	editErr error // returned after an update took effect
}

func (c *memoryGmailDraftClient) put(id string, raw []byte, thread string) *gmail.Draft {
	c.writes++
	c.next++
	if thread == "" {
		thread = "memory-thread"
	}
	draft := &gmail.Draft{ID: id, Message: gmail.RawMessage{
		ID: fmt.Sprintf("memory-message-%d", c.next), ThreadID: thread, Raw: bytes.Clone(raw),
	}}
	c.drafts[id] = draft
	return draft
}

func (c *memoryGmailDraftClient) CreateDraft(_ context.Context, raw []byte, thread string) (*gmail.Draft, error) {
	return c.put(fmt.Sprintf("memory-draft-%d", len(c.drafts)+1), raw, thread), nil
}

func (c *memoryGmailDraftClient) GetDraft(_ context.Context, id string) (*gmail.Draft, error) {
	if draft := c.drafts[id]; draft != nil {
		return draft, nil
	}
	return nil, &gmail.NotFoundError{}
}

func (c *memoryGmailDraftClient) UpdateDraft(_ context.Context, id string, raw []byte, thread string) (*gmail.Draft, error) {
	draft := c.put(id, raw, thread)
	if err := c.editErr; err != nil {
		c.editErr = nil
		return nil, err
	}
	return draft, nil
}

func (c *memoryGmailDraftClient) DeleteDraft(_ context.Context, id string) error {
	delete(c.drafts, id)
	return nil
}

func (c *memoryGmailDraftClient) ListSendAs(context.Context) ([]gmail.SendAs, error) {
	return []gmail.SendAs{{Email: "owner@example.test", Primary: true, VerificationStatus: "accepted"}}, nil
}

func (c *memoryGmailDraftClient) Close() error { return nil }

// attachDraftFixture is one mailbox of either provider, with the archive's
// attachment store behind the daemon.
type attachDraftFixture struct {
	store    *store.Store
	source   *store.Source
	parentID int64
	from     string
	adapter  *storeAPIAdapter
	dir      string
	gmail    *memoryGmailDraftClient
	imap     draftReplyFixture
}

func newAttachDraftFixture(t *testing.T, provider string) attachDraftFixture {
	t.Helper()
	var f attachDraftFixture
	if provider == sourceTypeGmail {
		g := newGmailDraftTestFixture(t)
		client := &memoryGmailDraftClient{drafts: map[string]*gmail.Draft{}}
		g.adapter.gmailDraftClientFactory = func(context.Context, *store.Source) (gmail.DraftAPI, error) { return client, nil }
		f = attachDraftFixture{store: g.store, source: g.source, parentID: g.parentID, from: g.source.Identifier, adapter: g.adapter, gmail: client}
	} else {
		i := newDraftReplyFixture(t)
		f = attachDraftFixture{store: i.store, source: i.source, parentID: i.parentID, from: testutil.IMAPTestUsername, adapter: i.grantedAdapter(), imap: i}
		f.adapter.config = &config.Config{Data: config.DataConfig{DataDir: t.TempDir()}}
	}
	f.dir = f.adapter.config.AttachmentsDir()
	maintenance, err := newAttachmentMaintenance(f.store, f.dir, testLoggerValue(), true)
	require.NoError(t, err)
	t.Cleanup(func() { _ = maintenance.close() })
	f.adapter.attachmentMaintenance = maintenance
	return f
}

func forEachDraftProvider(t *testing.T, run func(t *testing.T, f attachDraftFixture)) {
	t.Helper()
	for _, provider := range []string{"imap", sourceTypeGmail} {
		t.Run(provider, func(t *testing.T) { run(t, newAttachDraftFixture(t, provider)) })
	}
}

// archive stores one attachment on messageID and returns its archive ID.
func (f attachDraftFixture) archive(t *testing.T, messageID int64, name, mimeType string, content []byte) int64 {
	t.Helper()
	digest := sha256.Sum256(content)
	hash := hex.EncodeToString(digest[:])
	path := filepath.Join(f.dir, hash[:2], hash)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, content, 0o600))
	require.NoError(t, f.store.UpsertAttachmentRecord(t.Context(), messageID, store.AttachmentWrite{
		Filename: name, MIMEType: mimeType, StoragePath: hash[:2] + "/" + hash, ContentHash: hash,
		Size: int64(len(content)), SourcePartKey: "mime:" + name, State: attachmentpolicy.StateStored,
	}))
	var id int64
	require.NoError(t, f.store.DB().QueryRowContext(t.Context(), f.store.Rebind(
		`SELECT id FROM attachments WHERE message_id = ? AND source_part_key = ?`), messageID, "mime:"+name).Scan(&id))
	return id
}

func (f attachDraftFixture) blobPath(content []byte) string {
	digest := sha256.Sum256(content)
	hash := hex.EncodeToString(digest[:])
	return filepath.Join(f.dir, hash[:2], hash)
}

// otherMessage archives a message on another mailbox, or on this one when
// source is nil.
func (f attachDraftFixture) otherMessage(t *testing.T, source *store.Source, key, body string) int64 {
	t.Helper()
	const from = "sender@example.test"
	if source == nil {
		source = f.source
	}
	conversation, err := f.store.EnsureConversation(t.Context(), source.ID, "thread-"+key, "Files")
	require.NoError(t, err)
	sender, err := f.store.EnsureParticipant(from, "", "example.test")
	require.NoError(t, err)
	id, err := f.store.PersistMessage(&store.MessagePersistData{
		Message: &store.Message{
			SourceID: source.ID, SourceMessageID: key, ConversationID: conversation,
			MessageType: store.MessageTypeEmail, SenderID: sql.NullInt64{Int64: sender, Valid: true},
			Subject: sql.NullString{String: "Files", Valid: true},
		},
		BodyText:   sql.NullString{String: body, Valid: true},
		RawMIME:    []byte("From: " + from + "\r\nSubject: Files\r\n\r\n" + body),
		Recipients: []store.RecipientSet{{Type: "from", ParticipantIDs: []int64{sender}, EmailAddresses: []string{from}}},
	})
	require.NoError(t, err)
	return id
}

func (f attachDraftFixture) ownerSession(t *testing.T) *sdkmcp.ClientSession {
	t.Helper()
	server := mcpDraftTestDaemon(t, f.adapter, nil)
	return mcpDraftTestSession(withStoreResolverConfig(t, &config.Config{
		HomeDir: t.TempDir(), Data: config.DataConfig{DataDir: t.TempDir()},
		Remote: config.RemoteConfig{URL: server.URL, APIKey: "owner-test-key", AllowInsecure: true},
	}), t)
}

func (f attachDraftFixture) agentSession(t *testing.T, permissions ...string) *sdkmcp.ClientSession {
	t.Helper()
	server := mcpDraftTestDaemon(t, f.adapter, nil)
	return mcpDraftTestSession(mcpDraftAgentContext(t, server, f.source.ID, permissions), t)
}

// providerDrafts returns the raw messages the provider holds now.
func (f attachDraftFixture) providerDrafts(t *testing.T) [][]byte {
	t.Helper()
	var raws [][]byte
	if f.gmail != nil {
		for _, draft := range f.gmail.drafts {
			raws = append(raws, draft.Message.Raw)
		}
		return raws
	}
	client, err := imapclient.DialInsecure(f.imap.config.Addr(), nil)
	require.NoError(t, err)
	defer func() { _ = client.Close() }()
	require.NoError(t, client.Login(testutil.IMAPTestUsername, testutil.IMAPTestPassword).Wait())
	selected, err := client.Select("Drafts", nil).Wait()
	require.NoError(t, err)
	if selected.NumMessages == 0 {
		return nil
	}
	section := &emersionimap.FetchItemBodySection{Peek: true}
	all := emersionimap.SeqSet{}
	all.AddRange(1, selected.NumMessages)
	messages, err := client.Fetch(all, &emersionimap.FetchOptions{BodySection: []*emersionimap.FetchItemBodySection{section}}).Collect()
	require.NoError(t, err)
	for _, message := range messages {
		raws = append(raws, message.FindBodySection(section))
	}
	return raws
}

func (f attachDraftFixture) providerFiles(t *testing.T) map[string]string {
	t.Helper()
	raws := f.providerDrafts(t)
	require.Len(t, raws, 1)
	parsed, err := msgmime.Parse(raws[0])
	require.NoError(t, err)
	files := map[string]string{}
	for _, part := range parsed.Attachments {
		files[part.Filename] = string(part.Content)
	}
	return files
}

func callDraftTool(t *testing.T, session *sdkmcp.ClientSession, tool string, args map[string]any) *sdkmcp.CallToolResult {
	t.Helper()
	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: tool, Arguments: args})
	require.NoError(t, err)
	return result
}

type draftToolOutput struct {
	Status      string `json:"status"`
	DraftID     string `json:"draft_id"`
	Revision    int64  `json:"revision"`
	MessageID   int64  `json:"message_id"`
	Content     string `json:"content"`
	Attachments []struct {
		ID       int64  `json:"attachment_id"`
		Filename string `json:"filename"`
		MimeType string `json:"mime_type"`
		Size     int64  `json:"size"`
	} `json:"attachments"`
}

func (o draftToolOutput) attachment(t *testing.T, name string) int64 {
	t.Helper()
	for _, attachment := range o.Attachments {
		if attachment.Filename == name {
			return attachment.ID
		}
	}
	require.Fail(t, "draft has no attachment", name)
	return 0
}

func draftToolSuccess(t *testing.T, result *sdkmcp.CallToolResult) draftToolOutput {
	t.Helper()
	text := mcpDraftResultText(t, result)
	require.False(t, result.IsError, text)
	var output draftToolOutput
	require.NoError(t, json.Unmarshal([]byte(text), &output))
	return output
}

func (f attachDraftFixture) composeArgs(attach ...int64) map[string]any {
	args := map[string]any{"source_id": f.source.ID, "from": f.from, "to": []string{"to@example.test"}, "subject": "Files", "body": "See the files."}
	if attach != nil {
		args["attach"] = attach
	}
	return args
}

func (f attachDraftFixture) replyArgs(attach ...int64) map[string]any {
	args := map[string]any{"message_id": f.parentID, "from": f.from, "body": "See the files."}
	if attach != nil {
		args["attach"] = attach
	}
	return args
}

func TestMCPDraftAttachArchivedFiles(t *testing.T) {
	for _, tool := range []string{mcpserver.ToolDraftCompose, mcpserver.ToolDraftReply} {
		t.Run(tool, func(t *testing.T) {
			forEachDraftProvider(t, func(t *testing.T, f attachDraftFixture) {
				t.Helper()
				assert, require := assert.New(t), require.New(t)
				pdf := []byte("%PDF-1.7\n\x00\x01 synthetic")
				latin := []byte("caf\xe9;1\r\n")
				first := f.archive(t, f.parentID, "Offre été.pdf", "application/pdf", pdf)
				second := f.archive(t, f.otherMessage(t, nil, "files", "two files"), "table.csv", "text/csv", latin)
				args := f.replyArgs(first, second)
				if tool == mcpserver.ToolDraftCompose {
					args = f.composeArgs(first, second)
				}
				session := f.ownerSession(t)

				args["validate_only"] = true
				assert.Equal("validated", draftToolSuccess(t, callDraftTool(t, session, tool, args)).Status)
				assert.Empty(f.providerDrafts(t), "validate_only writes nothing")
				delete(args, "validate_only")

				created := draftToolSuccess(t, callDraftTool(t, session, tool, args))
				assert.Equal("created", created.Status)
				assert.Equal(map[string]string{"Offre été.pdf": string(pdf), "table.csv": string(latin)}, f.providerFiles(t))

				got := draftToolSuccess(t, callDraftTool(t, session, mcpserver.ToolDraftGet, map[string]any{"draft_id": created.DraftID}))
				assert.Equal("See the files.", strings.TrimSpace(got.Content))
				require.Len(got.Attachments, 2)
				assert.Equal("Offre été.pdf", got.Attachments[0].Filename)
				assert.Equal("application/pdf", got.Attachments[0].MimeType)
				assert.Equal(int64(len(pdf)), got.Attachments[0].Size)
				assert.Equal("table.csv", got.Attachments[1].Filename)
				assert.Equal(int64(len(latin)), got.Attachments[1].Size)

				message, err := f.store.GetMessage(created.MessageID)
				require.NoError(err)
				assert.Len(message.Attachments, 2, "the archived draft lists its files")
			})
		})
	}
}

func TestMCPDraftAttachRefusesBeforeAnyWrite(t *testing.T) {
	forEachDraftProvider(t, func(t *testing.T, f attachDraftFixture) {
		t.Helper()
		good := f.archive(t, f.parentID, "good.pdf", "application/pdf", []byte("good"))
		same := f.archive(t, f.parentID, "copy.pdf", "application/pdf", []byte("good"))
		missing := f.archive(t, f.parentID, "missing.pdf", "application/pdf", []byte("missing"))
		require.NoError(t, os.Remove(f.blobPath([]byte("missing"))))
		corrupt := f.archive(t, f.parentID, "corrupt.pdf", "application/pdf", []byte("corrupt"))
		require.NoError(t, os.WriteFile(f.blobPath([]byte("corrupt")), []byte("tampere"), 0o600))
		large := f.archive(t, f.parentID, "large.bin", "application/octet-stream", []byte("large"))
		_, err := f.store.DB().ExecContext(t.Context(), f.store.Rebind(`UPDATE attachments SET size = ? WHERE id = ?`), int64(27<<20), large)
		require.NoError(t, err)
		session := f.ownerSession(t)
		for _, tc := range []struct {
			name, code string
			attach     []int64
		}{
			{"unknown", "attachment_unavailable", []int64{good, 999999}},
			{"missing file", "attachment_unreadable", []int64{good, missing}},
			{"corrupt file", "attachment_unreadable", []int64{corrupt}},
			{"same ID twice", "duplicate_attachment", []int64{good, good}},
			{"same file twice", "duplicate_attachment", []int64{good, same}},
			{"above the limit", "message_too_large", []int64{large}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				assert := assert.New(t)
				for _, args := range []map[string]any{f.composeArgs(tc.attach...), f.replyArgs(tc.attach...)} {
					tool := mcpserver.ToolDraftCompose
					if args["message_id"] != nil {
						tool = mcpserver.ToolDraftReply
					}
					for _, validateOnly := range []bool{true, false} {
						args["validate_only"] = validateOnly
						result := callDraftTool(t, session, tool, args)
						assert.True(result.IsError)
						assert.True(strings.HasPrefix(mcpDraftResultText(t, result), tc.code), mcpDraftResultText(t, result))
					}
				}
				assert.Empty(f.providerDrafts(t))
				assert.Zero(liveManagedDraftCount(t, f.store, f.source.SourceType+"_drafts", f.source.ID))
			})
		}
	})
}

func TestMCPDraftAttachFollowsAgentGrant(t *testing.T) {
	forEachDraftProvider(t, func(t *testing.T, f attachDraftFixture) {
		t.Helper()
		assert, require := assert.New(t), require.New(t)
		readable := f.archive(t, f.parentID, "readable.pdf", "application/pdf", []byte("\x00readable"))
		other, err := f.store.GetOrCreateSource("mbox", "other-mailbox")
		require.NoError(err)
		hidden := f.archive(t, f.otherMessage(t, other, "hidden", "hidden"), "hidden-name.pdf", "application/pdf", []byte("\x00hidden"))
		codes := f.archive(t, f.otherMessage(t, nil, "codes", "Your verification code is 482913"), "code-482913.pdf", "application/pdf", []byte("\x00code"))
		nested := f.archive(t, f.parentID, "mail.eml", "message/rfc822", []byte("Subject: inner\r\n\r\ninner"))

		refusal := func(result *sdkmcp.CallToolResult, id int64) string {
			require.True(result.IsError)
			return strings.ReplaceAll(mcpDraftResultText(t, result), strconv.FormatInt(id, 10), "ID")
		}
		noRead := f.agentSession(t, "draft.create", "draft.edit")
		want := refusal(callDraftTool(t, noRead, mcpserver.ToolDraftCompose, f.composeArgs(999999)), 999999)
		assert.Contains(want, "attachment_unavailable")
		assert.Equal(want, refusal(callDraftTool(t, noRead, mcpserver.ToolDraftCompose, f.composeArgs(readable)), readable),
			"a draft permission does not read an attachment")

		reader := f.agentSession(t, "draft.create", "draft.edit", "attachment.read")
		for name, id := range map[string]int64{"other mailbox": hidden, "verification code": codes, "attached message": nested} {
			assert.Equal(want, refusal(callDraftTool(t, reader, mcpserver.ToolDraftCompose, f.composeArgs(id)), id), name)
			assert.Equal(want, refusal(callDraftTool(t, reader, mcpserver.ToolDraftReply, f.replyArgs(id)), id), name)
		}
		assert.Empty(f.providerDrafts(t))

		created := draftToolSuccess(t, callDraftTool(t, reader, mcpserver.ToolDraftReply, f.replyArgs(readable)))
		assert.Equal(map[string]string{"readable.pdf": "\x00readable"}, f.providerFiles(t))
		edit := map[string]any{"draft_id": created.DraftID, "revision": 1, "body": "again", "attach": []int64{hidden}}
		assert.Equal(want, refusal(callDraftTool(t, reader, mcpserver.ToolDraftEdit, edit), hidden))
	})
}

func TestMCPDraftAttachCrossMailboxGrant(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	f := newAttachDraftFixture(t, "imap")
	other, err := f.store.GetOrCreateSource("mbox", "other-mailbox")
	require.NoError(err)
	id := f.archive(t, f.otherMessage(t, other, "other", "other"), "other.pdf", "application/pdf", []byte("\x00other"))

	// The grant can read both mailboxes, and still may not move a file between them.
	server := mcpDraftTestDaemon(t, f.adapter, nil)
	agent := mcpDraftTestSession(mcpDraftAgentContextForSources(t, server, []int64{f.source.ID, other.ID}, []string{"draft.create", "attachment.read"}), t)
	result := callDraftTool(t, agent, mcpserver.ToolDraftCompose, f.composeArgs(id))
	assert.True(result.IsError)
	assert.Contains(mcpDraftResultText(t, result), "attachment_unavailable")
	assert.Empty(f.providerDrafts(t))

	draftToolSuccess(t, callDraftTool(t, f.ownerSession(t), mcpserver.ToolDraftCompose, f.composeArgs(id)))
	assert.Equal(map[string]string{"other.pdf": "\x00other"}, f.providerFiles(t))
}

func TestMCPDraftReplyIdempotencyKeyCoversAttachments(t *testing.T) {
	forEachDraftProvider(t, func(t *testing.T, f attachDraftFixture) {
		t.Helper()
		assert, require := assert.New(t), require.New(t)
		one := f.archive(t, f.parentID, "one.pdf", "application/pdf", []byte("one"))
		two := f.archive(t, f.parentID, "two.pdf", "application/pdf", []byte("two"))
		session := f.ownerSession(t)
		reply := func(key string, attach ...int64) *sdkmcp.CallToolResult {
			args := f.replyArgs(attach...)
			args["idempotency_key"] = key
			return callDraftTool(t, session, mcpserver.ToolDraftReply, args)
		}
		created := draftToolSuccess(t, reply("k", one, two))
		replayed := draftToolSuccess(t, reply("k", two, one))
		assert.Equal("replayed", replayed.Status)
		assert.Equal(created.DraftID, replayed.DraftID)
		for name, attach := range map[string][]int64{"fewer": {one}, "none": nil} {
			result := reply("k", attach...)
			require.True(result.IsError, name)
			text := mcpDraftResultText(t, result)
			assert.True(strings.HasPrefix(text, "idempotency_conflict"), text)
			assert.Contains(text, created.DraftID)
		}

		// An edit changes the draft, not the request that the key stands for.
		got := draftToolSuccess(t, callDraftTool(t, session, mcpserver.ToolDraftGet, map[string]any{"draft_id": created.DraftID}))
		draftToolSuccess(t, callDraftTool(t, session, mcpserver.ToolDraftEdit, map[string]any{
			"draft_id": created.DraftID, "revision": 1, "body": "edited", "remove_attachment": []int64{got.attachment(t, "one.pdf")},
		}))
		assert.Equal("replayed", draftToolSuccess(t, reply("k", one, two)).Status)
		exists := reply("other", one)
		assert.True(exists.IsError)
		assert.True(strings.HasPrefix(mcpDraftResultText(t, exists), "draft_exists"))
		assert.Len(f.providerDrafts(t), 1)
	})
}

func TestMCPDraftEditAttachments(t *testing.T) {
	forEachDraftProvider(t, func(t *testing.T, f attachDraftFixture) {
		t.Helper()
		assert, require := assert.New(t), require.New(t)
		one := f.archive(t, f.parentID, "one.pdf", "application/pdf", []byte("one"))
		two := f.archive(t, f.parentID, "two.txt", "text/plain", []byte("two"))
		session := f.ownerSession(t)
		draft := draftToolSuccess(t, callDraftTool(t, session, mcpserver.ToolDraftCompose, f.composeArgs()))
		get := func() draftToolOutput {
			return draftToolSuccess(t, callDraftTool(t, session, mcpserver.ToolDraftGet, map[string]any{"draft_id": draft.DraftID}))
		}
		edit := func(body string, changes map[string]any) *sdkmcp.CallToolResult {
			args := map[string]any{"draft_id": draft.DraftID, "revision": get().Revision, "body": body}
			maps.Copy(args, changes)
			return callDraftTool(t, session, mcpserver.ToolDraftEdit, args)
		}

		assert.Equal("validated", draftToolSuccess(t, edit("v", map[string]any{"attach": []int64{one}, "validate_only": true})).Status)
		assert.Empty(f.providerFiles(t))

		output := draftToolSuccess(t, edit("with one", map[string]any{"attach": []int64{one}}))
		require.Len(output.Attachments, 1)
		assert.Equal(map[string]string{"one.pdf": "one"}, f.providerFiles(t))

		draftToolSuccess(t, edit("text only", nil))
		assert.Equal(map[string]string{"one.pdf": "one"}, f.providerFiles(t), "an edit without attachment arguments keeps the files")
		assert.Equal("text only", strings.TrimSpace(get().Content))

		again := edit("again", map[string]any{"attach": []int64{one}})
		assert.True(again.IsError)
		assert.True(strings.HasPrefix(mcpDraftResultText(t, again), "duplicate_attachment"))
		foreign := edit("foreign", map[string]any{"remove_attachment": []int64{one}})
		assert.True(foreign.IsError, "an ID from another message is not a file of the draft")
		assert.True(strings.HasPrefix(mcpDraftResultText(t, foreign), "attachment_not_in_draft"))

		draftToolSuccess(t, edit("swap", map[string]any{"attach": []int64{two}, "remove_attachment": []int64{get().attachment(t, "one.pdf")}}))
		assert.Equal(map[string]string{"two.txt": "two"}, f.providerFiles(t))
		draftToolSuccess(t, edit("bare", map[string]any{"remove_attachment": []int64{get().attachment(t, "two.txt")}}))
		assert.Empty(f.providerFiles(t))
		assert.Empty(get().Attachments)
		draftToolSuccess(t, edit("still editable", nil))
		assert.Equal("still editable", strings.TrimSpace(get().Content))
	})
}

func TestMCPDraftEditSwapsLargeAttachments(t *testing.T) {
	forEachDraftProvider(t, func(t *testing.T, f attachDraftFixture) {
		t.Helper()
		// One file fits the limit, and two do not.
		first := f.archive(t, f.parentID, "first.bin", "application/octet-stream", bytes.Repeat([]byte{1}, 14<<20))
		second := f.archive(t, f.parentID, "second.bin", "application/octet-stream", bytes.Repeat([]byte{2}, 14<<20))
		session := f.ownerSession(t)
		draft := draftToolSuccess(t, callDraftTool(t, session, mcpserver.ToolDraftCompose, f.composeArgs(first)))
		current := draftToolSuccess(t, callDraftTool(t, session, mcpserver.ToolDraftGet, map[string]any{"draft_id": draft.DraftID}))
		args := map[string]any{"draft_id": draft.DraftID, "revision": 1, "body": "swap", "attach": []int64{second}}
		both := callDraftTool(t, session, mcpserver.ToolDraftEdit, args)
		assert.True(t, both.IsError)
		assert.True(t, strings.HasPrefix(mcpDraftResultText(t, both), "message_too_large"))
		args["remove_attachment"] = []int64{current.attachment(t, "first.bin")}
		edited := draftToolSuccess(t, callDraftTool(t, session, mcpserver.ToolDraftEdit, args))
		require.Len(t, edited.Attachments, 1)
		assert.Equal(t, "second.bin", edited.Attachments[0].Filename)
	})
}

func TestMCPDraftAttachLargeEmail(t *testing.T) {
	// An attached email travels without base64, so 28 MiB fits the limit.
	f := newAttachDraftFixture(t, sourceTypeGmail)
	email := append([]byte("Subject: Large\r\n\r\n"), bytes.Repeat([]byte(strings.Repeat("x", 510)+"\r\n"), 28<<11)...)
	id := f.archive(t, f.parentID, "large.eml", "message/rfc822", email)
	draftToolSuccess(t, callDraftTool(t, f.ownerSession(t), mcpserver.ToolDraftCompose, f.composeArgs(id)))
	assert.Len(t, f.providerFiles(t)["large.eml"], len(email))
}

func TestMCPDraftEditAttachmentsOnForward(t *testing.T) {
	assert := assert.New(t)
	f := newAttachDraftFixture(t, "imap")
	one := f.archive(t, f.otherMessage(t, nil, "files", "file"), "one.pdf", "application/pdf", []byte("one"))
	session := f.ownerSession(t)
	forward := draftToolSuccess(t, callDraftTool(t, session, mcpserver.ToolDraftForward, map[string]any{
		"message_id": f.parentID, "source_id": f.source.ID, "from": f.from, "to": []string{"to@example.test"}, "body": "note",
	}))
	edited := draftToolSuccess(t, callDraftTool(t, session, mcpserver.ToolDraftEdit, map[string]any{
		"draft_id": forward.DraftID, "revision": 1, "body": "new note", "attach": []int64{one},
	}))
	assert.Len(edited.Attachments, 1)
	assert.Equal(map[string]string{"one.pdf": "one"}, f.providerFiles(t))
	assert.Contains(edited.Content, "Parent body")
}

func TestMCPDraftEditKeepsExternalGmailEdit(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	f := newAttachDraftFixture(t, sourceTypeGmail)
	one := f.archive(t, f.parentID, "one.pdf", "application/pdf", []byte("one"))
	two := f.archive(t, f.parentID, "two.pdf", "application/pdf", []byte("two"))
	session := f.ownerSession(t)
	draft := draftToolSuccess(t, callDraftTool(t, session, mcpserver.ToolDraftCompose, f.composeArgs(one)))

	// Gmail on the web rewrites the draft: rich body, both files, new part layout.
	raw := []byte("From: owner@example.test\r\nTo: to@example.test\r\nSubject: Files\r\nMessage-ID: <web@example.test>\r\nMIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=m\r\n\r\n--m\r\nContent-Type: multipart/alternative; boundary=a\r\n\r\n" +
		"--a\r\nContent-Type: text/plain; charset=UTF-8\r\n\r\nweb text\r\n--a\r\nContent-Type: text/html; charset=UTF-8\r\n\r\n<div>web text</div>\r\n--a--\r\n" +
		"--m\r\nContent-Type: application/pdf; name=\"one.pdf\"\r\nContent-Disposition: attachment; filename=\"one.pdf\"\r\nContent-Transfer-Encoding: base64\r\n\r\nb25l\r\n" +
		"--m\r\nContent-Type: image/png; name=\"web.png\"\r\nContent-Disposition: attachment; filename=\"web.png\"\r\nContent-Transfer-Encoding: base64\r\n\r\nd2Vi\r\n--m--\r\n")
	for id := range f.gmail.drafts {
		f.gmail.put(id, raw, "memory-thread")
	}
	refused := callDraftTool(t, session, mcpserver.ToolDraftEdit, map[string]any{
		"draft_id": draft.DraftID, "revision": 1, "body": "mine", "attach": []int64{two},
	})
	require.True(refused.IsError)
	assert.True(strings.HasPrefix(mcpDraftResultText(t, refused), "changed_externally"))
	assert.Equal(raw, f.providerDrafts(t)[0], "the external edit is not overwritten")

	got := draftToolSuccess(t, callDraftTool(t, session, mcpserver.ToolDraftGet, map[string]any{"draft_id": draft.DraftID}))
	require.Len(got.Attachments, 2)
	draftToolSuccess(t, callDraftTool(t, session, mcpserver.ToolDraftEdit, map[string]any{
		"draft_id": draft.DraftID, "revision": got.Revision, "body": "web text", "attach": []int64{two},
		"remove_attachment": []int64{got.attachment(t, "one.pdf")},
	}))
	assert.Equal(map[string]string{"web.png": "web", "two.pdf": "two"}, f.providerFiles(t))
	assert.Contains(string(f.providerDrafts(t)[0]), "<div>web text</div>")
}

func TestMCPDraftEditAttachmentRetryAfterLostGmailResponse(t *testing.T) {
	for _, tc := range []struct {
		name  string
		same  bool
		error string
	}{{name: "same request", same: true}, {name: "without the attachment", error: "revision_mismatch"}} {
		t.Run(tc.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			f := newAttachDraftFixture(t, sourceTypeGmail)
			one := f.archive(t, f.parentID, "one.pdf", "application/pdf", []byte("one"))
			session := f.ownerSession(t)
			draft := draftToolSuccess(t, callDraftTool(t, session, mcpserver.ToolDraftCompose, f.composeArgs()))
			args := map[string]any{"draft_id": draft.DraftID, "revision": 1, "body": "edited", "attach": []int64{one}}
			f.gmail.editErr = &gmail.DraftWriteError{State: gmail.DraftStateRemoteUnknown, Code: "remote_unknown", Err: context.DeadlineExceeded}
			require.True(callDraftTool(t, session, mcpserver.ToolDraftEdit, args).IsError)
			// The write reached Gmail, so its new message ID is what a later read records.
			pending, err := f.store.GetGmailDraft(draft.DraftID)
			require.NoError(err)
			require.NotNil(pending.Pending)
			for _, remote := range f.gmail.drafts {
				require.NoError(f.store.RecordGmailDraftOutcomeContext(t.Context(), draft.DraftID, 1, "remote_unknown", remote.Message.ID))
			}
			if !tc.same {
				delete(args, "attach")
			}
			result := callDraftTool(t, session, mcpserver.ToolDraftEdit, args)
			if tc.error != "" {
				require.True(result.IsError)
				assert.True(strings.HasPrefix(mcpDraftResultText(t, result), tc.error), mcpDraftResultText(t, result))
			} else {
				recovered := draftToolSuccess(t, result)
				assert.Equal("recovered", recovered.Status)
			}
			got := draftToolSuccess(t, callDraftTool(t, session, mcpserver.ToolDraftGet, map[string]any{"draft_id": draft.DraftID}))
			assert.Len(got.Attachments, 1)
			assert.Equal(map[string]string{"one.pdf": "one"}, f.providerFiles(t))
		})
	}
}

func TestIMAPDraftRecoverPublishesNewAttachment(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	f := newAttachDraftFixture(t, "imap")
	one := f.archive(t, f.parentID, "one.pdf", "application/pdf", []byte("one"))
	session := f.ownerSession(t)
	draft := draftToolSuccess(t, callDraftTool(t, session, mcpserver.ToolDraftCompose, f.composeArgs()))
	current, err := f.store.GetIMAPDraft(draft.DraftID)
	require.NoError(err)
	currentRaw, err := f.store.GetMessageRaw(current.CurrentMessageID)
	require.NoError(err)
	replacement, _, err := f.adapter.buildDraftEdit(t.Context(), draftLifecycleIntent{Body: "edited", Attach: []int64{one}}, nil, f.source.ID, current.CurrentMessageID, currentRaw)
	require.NoError(err)

	// The edit stopped after APPEND, before the archive published the replacement.
	_, err = f.store.ClaimIMAPDraftContext(t.Context(), draft.DraftID, 1, store.IMAPDraftOperationEdit, replacement.Raw)
	require.NoError(err)
	client := imaplib.NewClient(f.imap.config, testutil.IMAPTestPassword)
	appended, err := client.AppendDraft(t.Context(), "Drafts", replacement.Raw)
	require.NoError(err)
	require.NoError(client.Close())
	require.NoError(f.store.RecordIMAPDraftOutcomeContext(t.Context(), draft.DraftID, 1, appended.Code, &store.IMAPDraftReceipt{
		SourceID: f.source.ID, Mailbox: "Drafts", UIDValidity: appended.UIDValidity, UID: appended.UID,
	}))

	var events int
	require.NoError(replyDraftLifecycle(t, f.adapter, &events, "draft-recover", draft.DraftID, "--revision", "1", "--json"))
	assert.Equal(1, events)
	got := draftToolSuccess(t, callDraftTool(t, session, mcpserver.ToolDraftGet, map[string]any{"draft_id": draft.DraftID}))
	require.Len(got.Attachments, 1)
	assert.Equal("one.pdf", got.Attachments[0].Filename)
	assert.Equal(map[string]string{"one.pdf": "one"}, f.providerFiles(t))
}

func TestMCPDraftGetOmitsLargeRawMIME(t *testing.T) {
	assert := assert.New(t)
	f := newAttachDraftFixture(t, "imap")
	id := f.archive(t, f.parentID, "big.bin", "application/octet-stream", bytes.Repeat([]byte{0, 1, 2, 3}, 100_000))
	session := f.ownerSession(t)
	draft := draftToolSuccess(t, callDraftTool(t, session, mcpserver.ToolDraftCompose, f.composeArgs(id)))
	text := mcpDraftResultText(t, callDraftTool(t, session, mcpserver.ToolDraftGet, map[string]any{"draft_id": draft.DraftID}))
	assert.Less(len(text), 10_000)
	assert.Contains(text, `"raw_mime_omitted":true`)
	assert.Contains(text, "big.bin")
}

func replyDraftLifecycle(t *testing.T, adapter *storeAPIAdapter, events *int, args ...string) error {
	t.Helper()
	return adapter.runCLIDraftLifecycle(t.Context(), api.CLIRunRequest{Args: args}, func(api.CLIRunEvent) error {
		*events++
		return nil
	})
}

// The server took the edit, but the archive could not close it. The retry of
// the same edit closes it and does not append again.
func TestIMAPDraftEditRetryFinishesRemoval(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	f := newAttachDraftFixture(t, "imap")
	if f.store.IsPostgreSQL() {
		t.Skip("the test forces the failure with an SQLite trigger")
	}
	one := f.archive(t, f.parentID, "one.pdf", "application/pdf", []byte("one"))
	two := f.archive(t, f.parentID, "two.pdf", "application/pdf", []byte("two"))
	session := f.ownerSession(t)
	draft := draftToolSuccess(t, callDraftTool(t, session, mcpserver.ToolDraftCompose, f.composeArgs()))
	_, err := f.store.DB().ExecContext(t.Context(), `
		CREATE TRIGGER fail_draft_finish AFTER UPDATE OF pending_code ON imap_drafts WHEN NEW.pending_code = 'removed'
		BEGIN UPDATE imap_drafts SET revision = NEW.revision + 1 WHERE draft_id = NEW.draft_id; END`)
	require.NoError(err)
	result := callDraftTool(t, session, mcpserver.ToolDraftEdit, map[string]any{
		"draft_id": draft.DraftID, "revision": 1, "body": "edited", "attach": []int64{one},
	})
	require.True(result.IsError)
	require.Contains(mcpDraftResultText(t, result), "cleanup_local_failed")
	_, err = f.store.DB().ExecContext(t.Context(), "DROP TRIGGER fail_draft_finish")
	require.NoError(err)
	edited := draftToolSuccess(t, callDraftTool(t, session, mcpserver.ToolDraftGet, map[string]any{"draft_id": draft.DraftID}))

	retry := map[string]any{"draft_id": draft.DraftID, "revision": edited.Revision, "body": "edited", "attach": []int64{two}}
	refused := callDraftTool(t, session, mcpserver.ToolDraftEdit, retry)
	require.True(refused.IsError)
	assert.Contains(mcpDraftResultText(t, refused), "pending_operation")
	retry["attach"] = []int64{one}
	got := draftToolSuccess(t, callDraftTool(t, session, mcpserver.ToolDraftEdit, retry))
	assert.Equal("edited", got.Status)
	assert.Equal(map[string]string{"one.pdf": "one"}, f.providerFiles(t))
}

func TestDraftAttachStaysInsideVisibleSources(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	f := newAttachDraftFixture(t, "imap")
	other, err := f.store.GetOrCreateSource("mbox", "other-user")
	require.NoError(err)
	hidden := f.archive(t, f.otherMessage(t, other, "hidden", "hidden"), "hidden.pdf", "application/pdf", []byte("hidden"))
	ctx := sourcescope.WithSourceIDs(t.Context(), []int64{f.source.ID})
	args := []string{"draft-compose", "--source-id", strconv.FormatInt(f.source.ID, 10), "--from", f.from, "--to", "to@example.test", "--body", "text", "--attach"}
	run := func(id int64) string {
		var hint string
		err := f.adapter.runCLIComposeDraft(ctx, api.CLIRunRequest{Args: append(slices.Clip(args), strconv.FormatInt(id, 10))}, func(event api.CLIRunEvent) error {
			hint += event.Data
			return nil
		})
		require.Error(err)
		return strings.ReplaceAll(err.Error()+hint, strconv.FormatInt(id, 10), "N")
	}
	refusal := run(hidden)
	assert.Contains(refusal, "attachment_unavailable")
	assert.Equal(run(999999), refusal, "a hidden file reads like an unknown one")
	assert.Empty(f.providerDrafts(t))
}

func TestDraftAttachFlagsRefuseOtherDrafts(t *testing.T) {
	require := require.New(t)
	for _, value := range []string{"0", "-1", "/etc/hosts", "https://example.test/file"} {
		_, err := parseDraftComposeArgs([]string{"draft-compose", "--source-id", "1", "--to", "to@example.test", "--body", "text", "--attach", value})
		require.ErrorContains(err, "invalid_args", value)
	}
	_, err := parseDraftComposeArgs([]string{"draft-compose", "--conversation", "1", "--body", "text", "--attach", "1"})
	require.ErrorContains(err, "invalid_args")
	_, err = parseDraftForwardArgs([]string{"draft-forward", "1", "--attach", "1"})
	require.ErrorContains(err, "invalid_args")
	_, err = parseDraftLifecycleArgs([]string{"draft-delete", "draft-1", "--revision", "1", "--remove-attachment", "1"})
	require.ErrorContains(err, "invalid_args")
}

func TestMCPDraftReplayNeedsNoArchivedFile(t *testing.T) {
	forEachDraftProvider(t, func(t *testing.T, f attachDraftFixture) {
		t.Helper()
		assert, require := assert.New(t), require.New(t)
		one := f.archive(t, f.parentID, "one.pdf", "application/pdf", []byte("one"))
		two := f.archive(t, f.parentID, "two.pdf", "application/pdf", []byte("two"))
		session := f.ownerSession(t)
		reply := func(id int64) *sdkmcp.CallToolResult {
			args := f.replyArgs(id)
			args["idempotency_key"] = "k"
			return callDraftTool(t, session, mcpserver.ToolDraftReply, args)
		}
		created := draftToolSuccess(t, reply(one))
		replays := func(id int64, reason string) {
			replayed := draftToolSuccess(t, reply(id))
			assert.Equal("replayed", replayed.Status, reason)
			assert.Equal(created.DraftID, replayed.DraftID, reason)
		}

		require.NoError(os.Remove(f.blobPath([]byte("one"))))
		replays(one, "the file is gone")
		again := f.archive(t, f.otherMessage(t, nil, "again", "again"), "one.pdf", "application/pdf", []byte("one"))
		require.NotEqual(one, again)
		replays(again, "the same file has a new row")
		renamed := f.archive(t, f.parentID, "renamed.pdf", "application/pdf", []byte("one"))
		text := mcpDraftResultText(t, reply(renamed))
		assert.True(strings.HasPrefix(text, "idempotency_conflict"), "the same bytes with another name: %s", text)
		rename := f.store.Rebind(`UPDATE attachments SET filename = ? WHERE id = ?`)
		_, err := f.store.DB().ExecContext(t.Context(), rename, "repaired.pdf", one)
		require.NoError(err)
		replays(one, "the row has a new name")
		_, err = f.store.DB().ExecContext(t.Context(), f.store.Rebind(`DELETE FROM attachments WHERE id = ?`), one)
		require.NoError(err)
		replays(one, "the row is gone")

		require.NoError(os.Remove(f.blobPath([]byte("two"))))
		for _, id := range []int64{two, 999999} {
			text := mcpDraftResultText(t, reply(id))
			assert.True(strings.HasPrefix(text, "idempotency_conflict"), text)
		}
		assert.Len(f.providerDrafts(t), 1)
	})
}

func TestMCPDraftAttachKeepsLongNames(t *testing.T) {
	forEachDraftProvider(t, func(t *testing.T, f attachDraftFixture) {
		t.Helper()
		assert := assert.New(t)
		name := strings.Repeat("報告書", 80) + ".pdf"
		id := f.archive(t, f.parentID, name, "application/pdf", []byte("long"))
		session := f.ownerSession(t)
		draft := draftToolSuccess(t, callDraftTool(t, session, mcpserver.ToolDraftCompose, f.composeArgs(id)))
		for _, step := range []string{"composed", "edited"} {
			assert.Equal(map[string]string{name: "long"}, f.providerFiles(t), step)
			for line := range bytes.SplitSeq(f.providerDrafts(t)[0], []byte("\r\n")) {
				assert.LessOrEqual(len(line), 998, step)
			}
			if step == "composed" {
				edited := draftToolSuccess(t, callDraftTool(t, session, mcpserver.ToolDraftEdit, map[string]any{"draft_id": draft.DraftID, "revision": 1, "body": "edited"}))
				assert.NotZero(edited.attachment(t, name))
			}
		}
	})
}

func TestMCPDraftAttachEmailWithLFLineEnds(t *testing.T) {
	forEachDraftProvider(t, func(t *testing.T, f attachDraftFixture) {
		t.Helper()
		email := "Subject: inner\n\ninner text\n"
		id := f.archive(t, f.parentID, "mail.eml", "message/rfc822", []byte(email))
		session := f.ownerSession(t)
		draft := draftToolSuccess(t, callDraftTool(t, session, mcpserver.ToolDraftCompose, f.composeArgs(id)))
		assert.Equal(t, map[string]string{"mail.eml": email}, f.providerFiles(t))
		got := draftToolSuccess(t, callDraftTool(t, session, mcpserver.ToolDraftGet, map[string]any{"draft_id": draft.DraftID}))
		require.Len(t, got.Attachments, 1)
		assert.Equal(t, "application/octet-stream", got.Attachments[0].MimeType)
	})
}

func TestMCPDraftGetListsFilesWithoutName(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	f := newAttachDraftFixture(t, sourceTypeGmail)
	session := f.ownerSession(t)
	draft := draftToolSuccess(t, callDraftTool(t, session, mcpserver.ToolDraftCompose, f.composeArgs()))
	raw := []byte("From: owner@example.test\r\nTo: to@example.test\r\nSubject: Files\r\nMessage-ID: <app@example.test>\r\nMIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=m\r\n\r\n--m\r\nContent-Type: text/plain\r\n\r\napp text\r\n" +
		"--m\r\nContent-Type: application/pdf\r\nContent-Disposition: attachment\r\nContent-Transfer-Encoding: base64\r\n\r\nb25l\r\n" +
		"--m\r\nContent-Type: image/png\r\nContent-Transfer-Encoding: base64\r\n\r\nZm91cg==\r\n--m--\r\n")
	for id := range f.gmail.drafts {
		f.gmail.put(id, raw, "memory-thread")
	}
	edit := map[string]any{"draft_id": draft.DraftID, "revision": 1, "body": "mine"}
	require.True(callDraftTool(t, session, mcpserver.ToolDraftEdit, edit).IsError)
	check := func(reason string) {
		got := draftToolSuccess(t, callDraftTool(t, session, mcpserver.ToolDraftGet, map[string]any{"draft_id": draft.DraftID}))
		require.Len(got.Attachments, 2, reason)
		pdf, png := got.Attachments[0], got.Attachments[1]
		assert.Empty(pdf.Filename)
		assert.NotZero(pdf.ID)
		assert.Equal("application/pdf", pdf.MimeType)
		assert.Empty(png.Filename)
		assert.Zero(png.ID, "the archive has no row for this part")
		assert.Equal("image/png", png.MimeType)
		assert.Equal(int64(4), png.Size)
	}
	check("adopted")
	edit["revision"] = 2
	draftToolSuccess(t, callDraftTool(t, session, mcpserver.ToolDraftEdit, edit))
	check("edited")
}

func TestMCPDraftReplayWithAgentToken(t *testing.T) {
	forEachDraftProvider(t, func(t *testing.T, f attachDraftFixture) {
		t.Helper()
		assert := assert.New(t)
		content := []byte("\x00report")
		first := f.archive(t, f.parentID, "report.pdf", "application/pdf", content)
		copied := f.archive(t, f.otherMessage(t, nil, "copy", "a copy"), "report.pdf", "application/pdf", content)
		codes := f.otherMessage(t, nil, "codes", "Your verification code is 482913")
		same := f.archive(t, codes, "report.pdf", "application/pdf", content)
		other := f.archive(t, codes, "other.pdf", "application/pdf", []byte("\x00other"))
		reply := func(session *sdkmcp.ClientSession, id int64) string {
			args := f.replyArgs(id)
			args["idempotency_key"] = "k"
			return mcpDraftResultText(t, callDraftTool(t, session, mcpserver.ToolDraftReply, args))
		}
		agent := f.agentSession(t, "draft.create", "attachment.read")
		assert.Contains(reply(agent, first), `"status":"created"`)
		assert.Contains(reply(agent, first), `"status":"replayed"`)
		assert.Contains(reply(agent, copied), `"status":"replayed"`)
		answer := reply(agent, same)
		assert.True(strings.HasPrefix(answer, "idempotency_conflict"), answer)
		assert.Equal(reply(agent, other), answer)
		assert.Contains(reply(f.agentSession(t, "draft.create", "attachment.read", "verification.read"), same), `"status":"replayed"`)
		require.NoError(t, os.Remove(f.blobPath(content)))
		assert.Contains(reply(agent, first), `"status":"replayed"`)
	})
}
