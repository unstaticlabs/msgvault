package cmd

import (
	"fmt"
	"log/slog"
	"strconv"
	"sync/atomic"
	"testing"

	emersionimap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/gmail"
	imaplib "go.kenn.io/msgvault/internal/imap"
	"go.kenn.io/msgvault/internal/store"
	msgsync "go.kenn.io/msgvault/internal/sync"
	"go.kenn.io/msgvault/internal/testutil"
)

// syncSkippingDrafts runs a full sync with Drafts in imap_skip_folders.
func syncSkippingDrafts(t *testing.T, fixture draftReplyFixture) {
	t.Helper()
	client := imaplib.NewClient(fixture.config, testutil.IMAPTestPassword,
		imaplib.WithSavedFolderExclusions([]string{"Drafts"}))
	defer func() { require.NoError(t, client.Close()) }()
	options := msgsync.DefaultOptions()
	options.SourceType = "imap"
	options.NoResume = true
	summary, err := newMessageSyncer(client, fixture.store, options, testInvocationWithConfig(testConfigValue())).
		WithLogger(slog.New(slog.DiscardHandler)).
		FullWithFinalizer(t.Context(), fixture.source, func(summary *gmail.SyncSummary) error {
			return saveIMAPFolderStates(t.Context(), fixture.store, fixture.source, client, summary, options.Limit)
		})
	require.NoError(t, err)
	require.Zero(t, summary.Errors)
}

// Sync never sees a draft leave a skipped Drafts folder. draft-delete asks the
// server, finds the exact UID gone, and frees the message.
func TestDraftDeleteFreesAReplyThatLeftASkippedDraftsFolder(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	fixture := newDraftReplyFixture(t)
	adapter := fixture.grantedAdapter()
	events, err := fixture.run(t, adapter, "--body", "first reply", "--idempotency-key", "reply-1", "--json")
	require.NoError(err)
	require.Len(events, 1)
	var created draftReplyOutput
	decodeReplyDraftEvent(t, events[0], cliStreamStdout, &created)

	admin, err := imapclient.DialInsecure(fixture.config.Addr(), nil)
	require.NoError(err)
	require.NoError(admin.Login(testutil.IMAPTestUsername, testutil.IMAPTestPassword).Wait())
	require.NoError(admin.Create("INBOX", nil).Wait())
	require.NoError(admin.Close())
	testutil.ExpungeIMAPMessage(t, fixture.config.Addr(), "Drafts", emersionimap.UID(created.UID))
	syncSkippingDrafts(t, fixture)

	events, err = fixture.run(t, adapter, "--body", "new reply", "--json")
	require.Error(err)
	assert.Equal("draft_exists", err.Error())
	require.Len(events, 1)
	var existing draftLifecycleOutput
	decodeReplyDraftEvent(t, events[0], cliStreamStderr, &existing)
	assert.Contains(existing.NextStep, "msgvault draft-delete "+created.DraftID+" --revision 1")

	events, err = runReviewLifecycle(t, adapter, api.CLIRunDraftDeleteCommand, created.DraftID, "--revision", "1", "--json")
	require.NoError(err)
	require.Len(events, 1)
	var deleted draftLifecycleOutput
	decodeReplyDraftEvent(t, events[0], cliStreamStdout, &deleted)
	assert.Equal("already_absent", deleted.Status)
	assert.Equal("discarded", deleted.Lifecycle)
	require.NotNil(deleted.Observation)
	assert.Equal("absent", deleted.Observation.Code)

	events, err = fixture.run(t, adapter, "--body", "first reply", "--idempotency-key", "reply-1", "--json")
	require.Error(err)
	assert.Equal("draft_discarded", err.Error())
	require.Len(events, 1)
	assert.NotContains(events[0].Data, `"active"`)

	events, err = fixture.run(t, adapter, "--body", "new reply", "--json")
	require.NoError(err)
	require.Len(events, 1)
	var second draftReplyOutput
	decodeReplyDraftEvent(t, events[0], cliStreamStdout, &second)
	assert.NotEqual(created.DraftID, second.DraftID)
	assert.Equal(uint32(1), reviewDraftMailboxCount(t, fixture.config.Addr()))
}

type changedUIDValiditySession struct {
	imapserver.Session

	changed *atomic.Bool
}

func (s *changedUIDValiditySession) Select(
	mailbox string, options *emersionimap.SelectOptions,
) (*emersionimap.SelectData, error) {
	data, err := s.Session.Select(mailbox, options)
	if err != nil {
		return nil, fmt.Errorf("select mailbox: %w", err)
	}
	if !s.changed.Load() {
		return data, nil
	}
	renumbered := *data
	renumbered.UIDValidity++
	return &renumbered, nil
}

// After UIDVALIDITY changes, a missing UID proves nothing: the draft may live
// on under another number. draft-delete keeps the managed draft.
func TestDraftDeleteKeepsADraftWhenUIDValidityChanged(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	var changed atomic.Bool
	addr, _ := startReviewCustomIMAPServer(t, func(session imapserver.Session) imapserver.Session {
		return &changedUIDValiditySession{Session: session, changed: &changed}
	})
	fixture := newReviewDraftReplyFixtureAtAddr(t, addr)
	adapter := fixture.grantedAdapter()
	created := createReviewDraft(t, fixture, adapter, "first reply")
	testutil.ExpungeIMAPMessage(t, addr, "Drafts", emersionimap.UID(1))
	changed.Store(true)

	_, err := runReviewLifecycle(t, adapter, api.CLIRunDraftDeleteCommand, created.DraftID, "--revision", "1", "--json")
	require.Error(err)
	assert.Equal("uidvalidity_mismatch", err.Error())
	draft, err := fixture.store.GetIMAPDraftContext(t.Context(), created.DraftID)
	require.NoError(err)
	assert.Nil(draft.DiscardedAt)
	assert.Nil(draft.Pending)
}

// Sync saw the draft leave the mailbox, so its key must not report an active
// draft: the retry would believe that the reply still waits in Drafts.
func TestDraftReplyKeyDoesNotReplayADraftThatLeftTheMailbox(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	fixture := newDraftReplyFixture(t)
	adapter := fixture.grantedAdapter()
	events, err := fixture.run(t, adapter, "--body", "first reply", "--idempotency-key", "reply-1", "--json")
	require.NoError(err)
	require.Len(events, 1)
	var created draftReplyOutput
	decodeReplyDraftEvent(t, events[0], cliStreamStdout, &created)
	testutil.ExpungeIMAPMessage(t, fixture.config.Addr(), "Drafts", emersionimap.UID(created.UID))
	require.NoError(fixture.store.ApplyIMAPMailboxDeltas(fixture.source.ID, []store.IMAPMailboxDelta{{
		Mailbox:      "Drafts",
		State:        store.IMAPFolderState{Mailbox: "Drafts", UIDValidity: created.UIDValidity, UIDNext: created.UID + 1},
		VanishedUIDs: []uint32{created.UID},
	}}))

	events, err = fixture.run(t, adapter, "--body", "first reply", "--idempotency-key", "reply-1", "--json")
	require.Error(err)
	assert.Equal("draft_discarded", err.Error())
	require.Len(events, 1)
	var gone draftLifecycleOutput
	decodeReplyDraftEvent(t, events[0], cliStreamStderr, &gone)
	assert.Equal("absent", gone.Lifecycle)
	assert.Equal(created.DraftID, gone.DraftID)
	assert.Zero(reviewDraftMailboxCount(t, fixture.config.Addr()))

	// draft-delete still settles the managed draft.
	events, err = runReviewLifecycle(t, adapter, api.CLIRunDraftDeleteCommand, created.DraftID,
		"--revision", strconv.FormatInt(created.Revision, 10), "--json")
	require.NoError(err)
	require.Len(events, 1)
	assert.Contains(events[0].Data, `"already_absent"`)
}
