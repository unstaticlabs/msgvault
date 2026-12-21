package cmd

import (
	"database/sql"
	"encoding/json"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	mcpserver "go.kenn.io/msgvault/internal/mcp"
	"go.kenn.io/msgvault/internal/store"
)

func gmailDraftMCPSession(t *testing.T, f gmailDraftTestFixture) *sdkmcp.ClientSession {
	t.Helper()
	server := mcpDraftTestDaemon(t, f.adapter, nil)
	ctx := withStoreResolverConfig(t, &config.Config{
		HomeDir: t.TempDir(), Data: config.DataConfig{DataDir: t.TempDir()},
		Remote: config.RemoteConfig{URL: server.URL, APIKey: "owner-test-key", AllowInsecure: true},
	})
	return mcpDraftTestSession(ctx, t)
}

func TestMCPReplyToSentMessage(t *testing.T) {
	for _, tc := range []struct {
		name, to  string
		ambiguous bool
	}{
		{name: "one correspondent", to: "contact@example.test"},
		{name: "multiple correspondents", to: "contact@example.test, other@example.test", ambiguous: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requirements, assertions := require.New(t), assert.New(t)
			f := newGmailDraftTestFixture(t)
			const alias = "alias@example.test"
			requirements.NoError(f.store.AddAccountIdentity(f.source.ID, alias, "manual"))
			ownerID, err := f.store.EnsureParticipant(f.source.Identifier, "", "example.test")
			requirements.NoError(err)
			parentID, err := f.store.PersistMessage(&store.MessagePersistData{
				Message: &store.Message{
					SourceID: f.source.ID, SourceMessageID: "sent-parent", ConversationID: f.conversationID,
					MessageType: store.MessageTypeEmail, SenderID: sql.NullInt64{Int64: ownerID, Valid: true},
					RFC822MessageID: sql.NullString{String: "sent@example.test", Valid: true},
				},
				RawMIME: []byte("From: owner@example.test\r\nTo: " + tc.to + "\r\nCc: copy@example.test\r\n" +
					"Subject: Question\r\nMessage-ID: <sent@example.test>\r\nReferences: <root@example.test>\r\n\r\nbody"),
				LabelRefs: []store.MessageLabelRef{{SourceLabelID: "SENT", Info: store.LabelInfo{Name: "Sent", Type: "system", SystemRole: store.LabelSystemRoleSent}}},
			})
			requirements.NoError(err)
			session := gmailDraftMCPSession(t, f)
			result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{
				Name:      mcpserver.ToolDraftReply,
				Arguments: map[string]any{"message_id": parentID, "from": alias, "account": f.source.Identifier, "body": "Follow up"},
			})
			requirements.NoError(err)
			text := mcpDraftResultText(t, result)
			if tc.ambiguous {
				requirements.True(result.IsError)
				assertions.Contains(text, "invalid_reply_metadata")
				assertions.Contains(text, "choose recipients explicitly")
				assertions.NotContains(text, "example.test")
				assertions.Zero(f.client.listCalls)
				assertions.Zero(f.client.createCalls)
				return
			}
			requirements.False(result.IsError, "%s", text)
			var receipt gmailDraftReplyOutput
			requirements.NoError(json.Unmarshal([]byte(text), &receipt))
			assertions.Equal("gmail-thread-1", receipt.ThreadID)
			message, err := f.store.GetMessageContext(t.Context(), receipt.MessageID)
			requirements.NoError(err)
			assertions.Equal(f.conversationID, message.ConversationID)
			assertions.Equal(alias, message.From)
			assertions.Equal([]string{tc.to}, message.To)
			assertions.Empty(message.Cc)
			raw, err := f.store.GetMessageRawContext(t.Context(), receipt.MessageID)
			requirements.NoError(err)
			assertions.Contains(string(raw), "To: <contact@example.test>\r\n")
			assertions.Contains(string(raw), "In-Reply-To: <sent@example.test>\r\n")
			assertions.Contains(string(raw), "References: <root@example.test> <sent@example.test>\r\n")
		})
	}
}

func TestMCPForwardRequiresIMAP(t *testing.T) {
	requirements, assertions := require.New(t), assert.New(t)
	f := newGmailDraftTestFixture(t)
	other, err := f.store.GetOrCreateSource("gmail", "other@example.test")
	requirements.NoError(err)
	requirements.NoError(f.store.AddAccountIdentity(other.ID, other.Identifier, "manual"))
	session := gmailDraftMCPSession(t, f)
	list, err := session.ListTools(t.Context(), nil)
	requirements.NoError(err)
	var description string
	for _, tool := range list.Tools {
		if tool.Name == mcpserver.ToolDraftForward {
			description = tool.Description
		}
	}
	assertions.Contains(description, "IMAP destination")
	assertions.Contains(description, "Gmail")
	for _, account := range []string{f.source.Identifier, other.Identifier} {
		result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{
			Name:      mcpserver.ToolDraftForward,
			Arguments: map[string]any{"message_id": f.parentID, "account": account, "to": []string{"contact@example.test"}},
		})
		requirements.NoError(err)
		requirements.True(result.IsError)
		text := mcpDraftResultText(t, result)
		assertions.Contains(text, "draft_disabled")
		assertions.Contains(text, "IMAP destination")
		assertions.Contains(text, "Gmail")
		assertions.NotContains(text, "example.test")
	}
	assertions.Zero(f.client.listCalls)
	assertions.Zero(f.client.createCalls)
}
