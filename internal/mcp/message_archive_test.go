package mcp

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/authz"
	"go.kenn.io/msgvault/internal/emailtags"
	"go.kenn.io/msgvault/internal/query/querytest"
)

type archiveToolBackend struct {
	change  emailtags.ArchiveChange
	failure error
}

func (b *archiveToolBackend) ArchiveMessage(_ context.Context, id int64, change emailtags.ArchiveChange) (*emailtags.ArchiveResult, error) {
	b.change = change
	if b.failure != nil {
		return nil, b.failure
	}
	return &emailtags.ArchiveResult{MessageID: id, Archived: *change.Archived, Changed: true, DryRun: change.DryRun}, nil
}
func TestArchiveMessageToolPolicyAndArguments(t *testing.T) {
	backend := &archiveToolBackend{}
	opts := ServeOptions{Engine: &querytest.MockEngine{}, MessageArchive: backend, AllowMailboxWrites: true, InboxArchiver: &fakeInboxArchiver{}}
	assert.NotContains(t, toolsByName(t, rawListTools(t, opts, false)), ToolArchiveMessage)
	require.Contains(t, toolsByName(t, rawListTools(t, opts, true)), ToolArchiveMessage)
	result := rawCallTool(t, opts, ToolArchiveMessage, map[string]any{"message_id": float64(7), "archived": false, "dry_run": true, "whole_chat": true})
	require.NotEqual(t, true, result["isError"])
	require.NotNil(t, backend.change.Archived)
	assert.False(t, *backend.change.Archived)
	assert.True(t, backend.change.DryRun)
	assert.True(t, backend.change.WholeChat)
	result = rawCallTool(t, opts, ToolArchiveMessage, map[string]any{"message_id": float64(7)})
	assert.Equal(t, true, result["isError"])
	backend.failure = emailtags.Failure("archive_unsupported", "Gmail only", nil, nil)
	result = rawCallTool(t, opts, ToolArchiveMessage, map[string]any{"message_id": float64(7), "archived": true})
	assert.Equal(t, "archive_unsupported", toolStructuredContent(t, result)["error"])
	opts.DelegatedOnly = true
	opts.GrantPermissions = []string{"message.read"}
	assert.NotContains(t, toolsByName(t, rawListTools(t, opts, true)), ToolArchiveMessage)
	opts.GrantPermissions = []string{"message.archive"}
	require.Contains(t, toolsByName(t, rawListTools(t, opts, true)), ToolArchiveMessage)
	assert.NotContains(t, toolsByName(t, rawListTools(t, opts, false)), ToolArchiveMessage)
	// A grant never stands in for --allow-mailbox-writes or the daemon seam.
	noFlag := opts
	noFlag.AllowMailboxWrites = false
	assert.NotContains(t, toolsByName(t, rawListTools(t, noFlag, true)), ToolArchiveMessage)
	noSeam := opts
	noSeam.InboxArchiver = nil
	assert.NotContains(t, toolsByName(t, rawListTools(t, noSeam, true)), ToolArchiveMessage)
}

// archive_message changes the live provider mailbox like archive_from_inbox, so
// it keeps the fork's contract: --allow-mailbox-writes and the daemon seam, and
// administrators only. A member key must never reach it, because the daemon
// sees the sidecar's own administrator key behind a key bound to no user.
func TestArchiveMessageKeepsTheMailboxWriteContract(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	backend := &archiveToolBackend{}
	archiver := &fakeInboxArchiver{}
	for _, tc := range []struct {
		name    string
		opts    ServeOptions
		exposed bool
	}{
		{"neither opt-in", ServeOptions{Engine: &querytest.MockEngine{}, MessageArchive: backend}, false},
		{"flag without the daemon seam", ServeOptions{Engine: &querytest.MockEngine{}, MessageArchive: backend, AllowMailboxWrites: true}, false},
		{"seam without the flag", ServeOptions{Engine: &querytest.MockEngine{}, MessageArchive: backend, InboxArchiver: archiver}, false},
		{"both", ServeOptions{Engine: &querytest.MockEngine{}, MessageArchive: backend, AllowMailboxWrites: true, InboxArchiver: archiver}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, present := toolsByName(t, rawListTools(t, tc.opts, true))[ToolArchiveMessage]
			assert.Equal(tc.exposed, present)
		})
	}

	opts := ServeOptions{
		Engine: &querytest.MockEngine{}, MessageArchive: backend, AllowMailboxWrites: true, InboxArchiver: archiver, AttachmentsDir: t.TempDir(),
	}
	handler := newMCPHTTPServer(opts, HTTPOptions{
		APIKey: "admin-secret-value", AllowWrites: true,
		Keys: []NamedKey{
			{Name: "curator", Key: "curator-secret-value", Role: authz.RoleMember},
			{Name: "reader", Key: "reader-secret-value", Role: authz.RoleViewer},
		},
	}).Handler
	admin, status := rawAuthorizedToolNames(t, handler, "Bearer admin-secret-value")
	require.Equal(http.StatusOK, status)
	assert.Contains(admin, ToolArchiveMessage)
	for _, key := range []string{"curator-secret-value", "reader-secret-value"} {
		names, status := rawAuthorizedToolNames(t, handler, "Bearer "+key)
		require.Equal(http.StatusOK, status)
		assert.NotContains(names, ToolArchiveMessage, key)
	}
}
