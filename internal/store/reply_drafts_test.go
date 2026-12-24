package store_test

import (
	"database/sql"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func replyDraftTestParent(t *testing.T, st *store.Store, sourceID, conversationID int64, sourceMessageID string) int64 {
	t.Helper()
	id, err := st.PersistMessage(&store.MessagePersistData{
		Message: &store.Message{
			SourceID: sourceID, SourceMessageID: sourceMessageID,
			ConversationID: conversationID, MessageType: store.MessageTypeEmail,
		},
		BodyText: sql.NullString{String: "question", Valid: true},
		RawMIME:  []byte("Subject: Question\r\n\r\nquestion\r\n"),
	})
	require.NoError(t, err)
	return id
}

func replyingTo(parentID int64, build func([]int64) *store.MessagePersistData) func([]int64) *store.MessagePersistData {
	return func(ids []int64) *store.MessagePersistData {
		data := build(ids)
		data.Message.ReplyToMessageID = sql.NullInt64{Int64: parentID, Valid: true}
		return data
	}
}

func TestLiveReplyDraftIDFollowsManagedGmailDrafts(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "alice@example.com")
	require.NoError(err)
	conversationID, err := st.EnsureConversation(t.Context(), source.ID, "thread-1", "Question")
	require.NoError(err)
	parentID := replyDraftTestParent(t, st, source.ID, conversationID, "gmail-parent-1")
	otherParentID := replyDraftTestParent(t, st, source.ID, conversationID, "gmail-parent-2")
	participants := []store.ParticipantPersistData{
		{EmailAddress: "alice@example.com", Domain: "example.com"},
		{EmailAddress: "user@example.com", Domain: "example.com"},
	}
	receiptFor := func(gmailDraftID, gmailMessageID string) store.GmailDraftReceipt {
		return store.GmailDraftReceipt{
			SourceID: source.ID, GmailDraftID: gmailDraftID, GmailMessageID: gmailMessageID, ThreadID: "thread-1",
		}
	}
	persist := func(gmailDraftID, gmailMessageID string, replyTo int64) store.GmailDraft {
		receipt := receiptFor(gmailDraftID, gmailMessageID)
		draft, err := st.PersistGmailDraftContext(t.Context(), receipt, participants,
			replyingTo(replyTo, gmailTestBuild(source.ID, conversationID, receipt, []byte("reply"))))
		require.NoError(err)
		return draft
	}
	discard := func(draft store.GmailDraft) {
		_, err := st.ClaimGmailDraftContext(t.Context(), draft.DraftID, draft.Revision, store.GmailDraftOperationDelete, nil)
		require.NoError(err)
		_, err = st.FinishGmailDraftDeleteContext(t.Context(), draft.DraftID, draft.Revision)
		require.NoError(err)
	}

	_, err = st.LiveReplyDraftIDContext(t.Context(), source.ID, parentID)
	require.ErrorIs(err, store.ErrReplyDraftNotFound)

	keyedID := store.ReplyDraftIDForKey(source.ID, parentID, "retry-1")
	receipt := receiptFor("gmail-draft-1", "gmail-message-1")
	first, err := st.PersistGmailDraftWithIDContext(t.Context(), keyedID, receipt, participants,
		replyingTo(parentID, gmailTestBuild(source.ID, conversationID, receipt, []byte("reply"))))
	require.NoError(err)
	assert.Equal(keyedID, first.DraftID)
	other := persist("gmail-draft-2", "gmail-message-2", otherParentID)

	live, err := st.LiveReplyDraftIDContext(t.Context(), source.ID, parentID)
	require.NoError(err)
	assert.Equal(first.DraftID, live)
	live, err = st.LiveReplyDraftIDContext(t.Context(), source.ID, otherParentID)
	require.NoError(err)
	assert.Equal(other.DraftID, live)
	otherSource, err := st.GetOrCreateSource("gmail", "bob@example.com")
	require.NoError(err)
	_, err = st.LiveReplyDraftIDContext(t.Context(), otherSource.ID, parentID)
	require.ErrorIs(err, store.ErrReplyDraftNotFound)

	// A duplicate written before the guard existed: the newest one answers.
	duplicate := persist("gmail-draft-3", "gmail-message-3", parentID)
	live, err = st.LiveReplyDraftIDContext(t.Context(), source.ID, parentID)
	require.NoError(err)
	assert.Equal(duplicate.DraftID, live)

	// Sync archives an edit made in Gmail before msgvault adopts it. The adopted
	// draft keeps answering the same parent.
	editedID, err := st.PersistMessage(&store.MessagePersistData{
		Message: &store.Message{
			SourceID: source.ID, SourceMessageID: "gmail-message-3-edited",
			ConversationID: conversationID, MessageType: store.MessageTypeEmail,
		},
		BodyText: sql.NullString{String: "edited in Gmail", Valid: true},
		RawMIME:  []byte("Subject: Re: Question\r\n\r\nedited in Gmail\r\n"),
	})
	require.NoError(err)
	observed := receiptFor("gmail-draft-3", "gmail-message-3-edited")
	adopted, err := st.AdoptGmailDraftObservationContext(t.Context(), duplicate.DraftID, duplicate.Revision, observed, participants,
		replyingTo(parentID, gmailTestBuild(source.ID, conversationID, observed, []byte("edited in Gmail"))))
	require.NoError(err)
	assert.Equal(editedID, adopted.CurrentMessageID)
	replyTo, err := st.GetMessageReplyToMessageIDContext(t.Context(), editedID)
	require.NoError(err)
	assert.Equal(sql.NullInt64{Int64: parentID, Valid: true}, replyTo)
	live, err = st.LiveReplyDraftIDContext(t.Context(), source.ID, parentID)
	require.NoError(err)
	assert.Equal(duplicate.DraftID, live)

	discard(adopted)
	live, err = st.LiveReplyDraftIDContext(t.Context(), source.ID, parentID)
	require.NoError(err)
	assert.Equal(first.DraftID, live)
	discard(first)
	_, err = st.LiveReplyDraftIDContext(t.Context(), source.ID, parentID)
	require.ErrorIs(err, store.ErrReplyDraftNotFound)
}

func TestLiveReplyDraftIDDropsIMAPDraftsThatLeftTheMailbox(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("imap", "imap://alice@example.com:143")
	require.NoError(err)
	conversationID, err := st.EnsureConversation(t.Context(), source.ID, "thread-1", "Question")
	require.NoError(err)
	parentID := replyDraftTestParent(t, st, source.ID, conversationID, "INBOX|9")
	receipt := store.IMAPDraftReceipt{SourceID: source.ID, Mailbox: "Drafts", UIDValidity: 7, UID: 42}
	draft, err := st.PersistIMAPDraftContext(t.Context(), receipt,
		[]store.ParticipantPersistData{
			{EmailAddress: "alice@example.com", Domain: "example.com"},
			{EmailAddress: "user@example.com", Domain: "example.com"},
		},
		func(ids []int64) *store.MessagePersistData {
			return &store.MessagePersistData{
				Message: &store.Message{
					SourceID: source.ID, SourceMessageID: store.IMAPDraftSourceMessageID(receipt),
					ConversationID: conversationID, MessageType: store.MessageTypeEmail,
					SenderID:         sql.NullInt64{Int64: ids[0], Valid: true},
					ReplyToMessageID: sql.NullInt64{Int64: parentID, Valid: true},
				},
				BodyText: sql.NullString{String: "reply", Valid: true},
				RawMIME:  []byte("From: alice@example.com\r\n\r\nreply\r\n"),
				Recipients: []store.RecipientSet{
					{Type: "from", ParticipantIDs: ids[:1], EmailAddresses: []string{"alice@example.com"}},
					{Type: "to", ParticipantIDs: ids[1:], EmailAddresses: []string{"user@example.com"}},
				},
			}
		})
	require.NoError(err)

	live, err := st.LiveReplyDraftIDContext(t.Context(), source.ID, parentID)
	require.NoError(err)
	assert.Equal(draft.DraftID, live)

	// Another client sent, deleted, or re-saved the draft, and sync saw its UID
	// vanish. Msgvault can no longer edit or delete it, so it stops blocking.
	require.NoError(st.ApplyIMAPMailboxDeltas(source.ID, []store.IMAPMailboxDelta{{
		Mailbox:      "Drafts",
		State:        store.IMAPFolderState{Mailbox: "Drafts", UIDValidity: 7, UIDNext: 43, HighestModSeq: 11},
		VanishedUIDs: []uint32{42},
	}}))
	_, err = st.LiveReplyDraftIDContext(t.Context(), source.ID, parentID)
	require.ErrorIs(err, store.ErrReplyDraftNotFound)
}

func TestLiveReplyDraftIDDropsIMAPDraftsSavedUnderAnotherUID(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("imap", "imap://alice@example.com:143")
	require.NoError(err)
	conversationID, err := st.EnsureConversation(t.Context(), source.ID, "thread-1", "Question")
	require.NoError(err)
	parentID := replyDraftTestParent(t, st, source.ID, conversationID, "INBOX|9")
	receipt := store.IMAPDraftReceipt{SourceID: source.ID, Mailbox: "Drafts", UIDValidity: 7, UID: 42}
	draft, err := st.PersistIMAPDraftContext(t.Context(), receipt,
		[]store.ParticipantPersistData{
			{EmailAddress: "alice@example.com", Domain: "example.com"},
			{EmailAddress: "user@example.com", Domain: "example.com"},
		},
		func(ids []int64) *store.MessagePersistData {
			return &store.MessagePersistData{
				Message: &store.Message{
					SourceID: source.ID, SourceMessageID: store.IMAPDraftSourceMessageID(receipt),
					ConversationID: conversationID, MessageType: store.MessageTypeEmail,
					SenderID:         sql.NullInt64{Int64: ids[0], Valid: true},
					ReplyToMessageID: sql.NullInt64{Int64: parentID, Valid: true},
				},
				BodyText: sql.NullString{String: "reply", Valid: true},
				RawMIME:  []byte("From: alice@example.com\r\n\r\nreply\r\n"),
				Recipients: []store.RecipientSet{
					{Type: "from", ParticipantIDs: ids[:1], EmailAddresses: []string{"alice@example.com"}},
					{Type: "to", ParticipantIDs: ids[1:], EmailAddresses: []string{"user@example.com"}},
				},
			}
		})
	require.NoError(err)

	live, err := st.LiveReplyDraftIDContext(t.Context(), source.ID, parentID)
	require.NoError(err)
	assert.Equal(draft.DraftID, live)

	// Another client re-saved the same content under a new UID. Sync links the
	// new copy to the archived message, but the managed UID is gone.
	require.NoError(st.ApplyIMAPMailboxDeltas(source.ID, []store.IMAPMailboxDelta{{
		Mailbox:      "Drafts",
		State:        store.IMAPFolderState{Mailbox: "Drafts", UIDValidity: 7, UIDNext: 44, HighestModSeq: 10},
		VanishedUIDs: []uint32{42},
		Memberships: []store.IMAPMembershipObservation{{
			Mailbox: "Drafts", UIDValidity: 7, UID: 43, ArchivedMessageID: draft.CurrentMessageID,
		}},
	}}))
	var linked int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT message_id FROM imap_message_memberships WHERE source_id = ? AND uid = 43`), source.ID).Scan(&linked))
	require.Equal(draft.CurrentMessageID, linked)
	_, err = st.LiveReplyDraftIDContext(t.Context(), source.ID, parentID)
	require.ErrorIs(err, store.ErrReplyDraftNotFound)
}

func TestReplyDraftIDForKeyNamesOneParentOnOneSource(t *testing.T) {
	assert := assert.New(t)
	id := store.ReplyDraftIDForKey(3, 42, "retry-1")
	assert.Regexp(`^draft-[0-9a-f]{32}$`, id)
	assert.Equal(id, store.ReplyDraftIDForKey(3, 42, "retry-1"))
	assert.NotEqual(id, store.ReplyDraftIDForKey(4, 42, "retry-1"))
	assert.NotEqual(id, store.ReplyDraftIDForKey(3, 43, "retry-1"))
	assert.NotEqual(id, store.ReplyDraftIDForKey(3, 42, "retry-2"))
}

func TestReplyDraftHasAttachmentsComparesTheFirstRequest(t *testing.T) {
	assert := assert.New(t)
	key := store.ReplyDraftIDForKey(3, 42, "retry-1")
	id := store.ReplyDraftIDWithAttachments(key, []int64{1, 2}, []string{"aa\x00a", "bb\x00b"})
	assert.True(store.ReplyDraftHasAttachments(id, key, []int64{9, 8}, []string{"bb\x00b", "aa\x00a"}), "same files, new rows")
	assert.True(store.ReplyDraftHasAttachments(id, key, []int64{2, 1}, nil), "same rows, files unknown")
	assert.True(store.ReplyDraftHasAttachments(id, key, []int64{2, 1}, []string{"aa\x00a", "bb\x00new"}), "same rows, a new name")
	assert.False(store.ReplyDraftHasAttachments(id, key, []int64{1, 9}, []string{"aa\x00a", "bb\x00new"}), "a new row with a new name")
	assert.False(store.ReplyDraftHasAttachments(id, key, []int64{1, 2}, []string{"aa\x00a", "cc\x00b"}), "a row ID with another file")
	assert.False(store.ReplyDraftHasAttachments(id, key, []int64{1}, nil))
	assert.False(store.ReplyDraftHasAttachments(id, key, nil, nil))
	idsOnly := id[:len(key)+strings.Index(id[len(key)+1:], "-")+1]
	assert.True(store.ReplyDraftHasAttachments(idsOnly, key, []int64{2, 1}, []string{"aa", "bb"}), "an older draft ID records the rows only")
	assert.False(store.ReplyDraftHasAttachments(idsOnly, key, []int64{9, 8}, []string{"aa", "bb"}))
	assert.True(store.ReplyDraftHasAttachments(key, key, nil, []string{}))
	assert.False(store.ReplyDraftHasAttachments(key, key, []int64{1}, nil))
}
