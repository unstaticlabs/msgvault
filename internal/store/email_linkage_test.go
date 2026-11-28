package store_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func linkageMessage(t *testing.T, st *store.Store, sourceID int64, key string) *store.Message {
	t.Helper()
	conversationID, err := st.EnsureConversation(t.Context(), sourceID, "thread-"+key, "[QA] Email linkage")
	require.NoError(t, err)
	return &store.Message{SourceID: sourceID, ConversationID: conversationID, SourceMessageID: key, MessageType: store.MessageTypeEmail, Subject: sql.NullString{String: "[QA] Email linkage", Valid: true}}
}

func TestEmailLinkagePersistsWithActualMessageAndRaw(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "qa-owner@example.test")
	requirements.NoError(err)
	raw := []byte("Message-ID: <incoming@example.test>\r\nIn-Reply-To: <root@example.test>\r\n\r\nOriginal body")
	id, err := st.PersistMessage(&store.MessagePersistData{Message: linkageMessage(t, st, source.ID, "incoming"), RawMIME: raw})
	requirements.NoError(err)
	facts, found, err := st.EmailLinkageEvidence(t.Context(), id)
	requirements.NoError(err)
	requirements.True(found)
	assertions.Equal("incoming@example.test", facts.MessageID)
	assertions.Equal([]string{"root@example.test"}, facts.Replies)
	assertions.Equal(map[string][]string{"reply": {"root@example.test"}}, linkageKeys(t, st, id))
	revision, err := st.DerivedDataRevision()
	requirements.NoError(err)
	requirements.NoError(st.UpsertMessageRaw(id, raw))
	after, err := st.DerivedDataRevision()
	requirements.NoError(err)
	assertions.Equal(revision, after)
	// A body change leaves the actual identity facts unchanged.
	requirements.NoError(st.UpsertMessageRaw(id, []byte("Message-ID: <incoming@example.test>\r\nIn-Reply-To: <root@example.test>\r\n\r\nNew body")))
	after, err = st.DerivedDataRevision()
	requirements.NoError(err)
	assertions.Equal(revision, after)
	requirements.NoError(st.UpsertMessageRaw(id, []byte("Message-ID: <incoming@example.test>\r\nIn-Reply-To: <different@example.test>\r\n\r\nBody")))
	after, err = st.DerivedDataRevision()
	requirements.NoError(err)
	assertions.Equal(revision+1, after)
	facts, found, err = st.EmailLinkageEvidence(t.Context(), id)
	requirements.NoError(err)
	requirements.True(found)
	assertions.Equal([]string{"different@example.test"}, facts.Replies)
	assertions.Equal(map[string][]string{"reply": {"different@example.test"}}, linkageKeys(t, st, id))
	requirements.NoError(st.UpsertMessageRawWithFormat(id, []byte(`{"source":"synthetic"}`), "json"))
	facts, found, err = st.EmailLinkageEvidence(t.Context(), id)
	requirements.NoError(err)
	assertions.Zero(facts.Version)
	assertions.False(found)
	assertions.Empty(linkageKeys(t, st, id))
	assertions.Equal("unsupported_raw", linkageOutcome(t, st, id))
}

func TestEmailLinkageRawAndFactsRollbackTogether(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "qa-owner@example.test")
	requirements.NoError(err)
	original := []byte("Message-ID: <original@example.test>\r\n\r\nBody")
	id, err := st.PersistMessage(&store.MessagePersistData{Message: linkageMessage(t, st, source.ID, "rollback"), RawMIME: original})
	requirements.NoError(err)
	before, err := st.DerivedDataRevision()
	requirements.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `DROP TABLE email_linkage_facts`)
	requirements.NoError(err)
	requirements.Error(st.UpsertMessageRaw(id, []byte("Message-ID: <changed@example.test>\r\n\r\nBody")))
	raw, err := st.GetMessageRaw(id)
	requirements.NoError(err)
	assertions.Equal(original, raw)
	after, err := st.DerivedDataRevision()
	requirements.NoError(err)
	assertions.Equal(before, after)
}

func TestEmailLinkageBackfillResumesPastCorruptRaw(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "qa-first@example.test")
	requirements.NoError(err)
	other, err := st.GetOrCreateSource("gmail", "qa-second@example.test")
	requirements.NoError(err)
	var ids []int64
	for i := range 3 {
		id, err := st.UpsertMessage(linkageMessage(t, st, source.ID, fmt.Sprintf("old-%d", i)))
		requirements.NoError(err)
		ids = append(ids, id)
		raw := []byte(fmt.Sprintf("Message-ID: <old-%d@example.test>\r\n\r\nBody", i))
		var compression any
		if i == 1 {
			raw = []byte("[QA] corrupt compression")
			compression = "zlib"
		}
		_, err = st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO message_raw (message_id, raw_data, raw_format, compression) VALUES (?, ?, 'mime', ?)`), id, raw, compression)
		requirements.NoError(err)
	}
	otherID, err := st.UpsertMessage(linkageMessage(t, st, other.ID, "other"))
	requirements.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO message_raw (message_id, raw_data, raw_format) VALUES (?, ?, 'mime')`), otherID, []byte("Message-ID: <other@example.test>\r\n\r\nBody"))
	requirements.NoError(err)
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = st.BackfillEmailLinkage(cancelled, source.ID, 1)
	requirements.Error(err)
	for i, id := range ids {
		result, err := st.BackfillEmailLinkage(t.Context(), source.ID, 1)
		requirements.NoError(err)
		assertions.Equal(1, result.Processed)
		assertions.Equal(id, result.LastMessageID)
		assertions.Equal(i == 2, result.Done)
		facts, found, err := st.EmailLinkageEvidence(t.Context(), id)
		requirements.NoError(err)
		requirements.True(found)
		if i == 1 {
			assertions.Equal("invalid_raw", facts.Outcome)
		} else {
			assertions.Equal(fmt.Sprintf("old-%d@example.test", i), facts.MessageID)
		}
	}
	before, err := st.DerivedDataRevision()
	requirements.NoError(err)
	again, err := st.BackfillEmailLinkage(t.Context(), source.ID, 1)
	requirements.NoError(err)
	assertions.Zero(again.Processed)
	assertions.True(again.Done)
	after, err := st.DerivedDataRevision()
	requirements.NoError(err)
	assertions.Equal(before, after)
	facts, found, err := st.EmailLinkageEvidence(t.Context(), otherID)
	requirements.NoError(err)
	assertions.Zero(facts.Version)
	assertions.False(found)
	// A later raw repair updates the previously corrupt message atomically,
	// without resetting its backfill checkpoint or contacting a provider.
	requirements.NoError(st.UpsertMessageRaw(ids[1], []byte("Message-ID: <repaired@example.test>\r\n\r\nBody")))
	facts, found, err = st.EmailLinkageEvidence(t.Context(), ids[1])
	requirements.NoError(err)
	requirements.True(found)
	assertions.Equal("complete", facts.Outcome)
	assertions.Equal("repaired@example.test", facts.MessageID)
}

func TestEmailLinkageSchemaUpgradeAndRepeatPreserveMessages(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "qa-upgrade@example.test")
	requirements.NoError(err)
	id, err := st.UpsertMessage(linkageMessage(t, st, source.ID, "existing"))
	requirements.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `DROP TABLE email_linkage_facts`)
	requirements.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `DROP TABLE email_linkage_checkpoints`)
	requirements.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `DELETE FROM applied_migrations WHERE name = 'email_linkage_schema'`)
	requirements.NoError(err)
	requirements.NoError(st.InitSchema())
	requirements.NoError(st.InitSchema())
	var count int
	requirements.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM messages WHERE id = ?`), id).Scan(&count))
	assertions.Equal(1, count)
	facts, found, err := st.EmailLinkageEvidence(t.Context(), id)
	requirements.NoError(err)
	assertions.Zero(facts.Version)
	assertions.False(found)
	applied, err := st.IsMigrationApplied("email_linkage_schema")
	requirements.NoError(err)
	assertions.True(applied)
	requirements.NoError(st.UpsertMessageRaw(id, []byte("Message-ID: <existing@example.test>\r\n\r\nBody")))
	facts, found, err = st.EmailLinkageEvidence(t.Context(), id)
	requirements.NoError(err)
	requirements.True(found)
	assertions.Equal(mime.EmailLinkageVersion, facts.Version)
}

func TestEmailLinkageBackfillPreservesMissingRawAndRepairsEarlierMissingSeed(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	st := testutil.NewTestStore(t)
	ctx := t.Context()
	source, err := st.GetOrCreateSource("gmail", "qa-old-archive@example.test")
	requirements.NoError(err)
	missing, err := st.UpsertMessage(linkageMessage(t, st, source.ID, "missing"))
	requirements.NoError(err)
	unsupported, err := st.UpsertMessage(linkageMessage(t, st, source.ID, "unsupported"))
	requirements.NoError(err)
	requirements.NoError(st.UpsertMessageRawWithFormat(unsupported, []byte(`{"synthetic":true}`), "json"))
	// Model an archive whose messages predate the additive identity schema.
	_, err = st.DB().ExecContext(t.Context(), `DELETE FROM email_work_seeds`)
	requirements.NoError(err)
	result, err := st.BackfillEmailLinkage(ctx, source.ID, 10)
	requirements.NoError(err)
	assertions.Equal(2, result.Processed)
	assertions.True(result.Done)
	facts, found, err := st.EmailLinkageEvidence(ctx, missing)
	requirements.NoError(err)
	requirements.True(found)
	assertions.Equal("missing_raw", facts.Outcome)
	facts, found, err = st.EmailLinkageEvidence(ctx, unsupported)
	requirements.NoError(err)
	requirements.True(found)
	assertions.Equal("unsupported_raw", facts.Outcome)
	seed, err := st.EmailWorkSeedForMessage(ctx, missing)
	requirements.NoError(err)
	assertions.Equal(missing, seed.AnchorMessageID)
	oldRevision, err := st.DerivedDataRevision()
	requirements.NoError(err)
	// A pre-checkpoint missing allocation is repaired, even though the max message
	// ID is unchanged; repair is cache-visible and the checkpoint cannot regress.
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`DELETE FROM email_work_seeds WHERE live_message_id = ?`), missing)
	requirements.NoError(err)
	repaired, err := st.BackfillEmailLinkage(ctx, source.ID, 10)
	requirements.NoError(err)
	assertions.Equal(1, repaired.Processed)
	assertions.Equal(1, repaired.Changed)
	assertions.Equal(unsupported, repaired.LastMessageID)
	after, err := st.DerivedDataRevision()
	requirements.NoError(err)
	assertions.Equal(oldRevision+1, after)
	again, err := st.BackfillEmailLinkage(ctx, source.ID, 10)
	requirements.NoError(err)
	assertions.Zero(again.Processed)
	after, err = st.DerivedDataRevision()
	requirements.NoError(err)
	assertions.Equal(oldRevision+1, after)
	requirements.NoError(st.UpsertMessageRaw(missing, []byte("Message-ID: <recovered@example.test>\r\n\r\n[QA] Body")))
	facts, found, err = st.EmailLinkageEvidence(ctx, missing)
	requirements.NoError(err)
	requirements.True(found)
	assertions.Equal("complete", facts.Outcome)
}

// Native raw revision is independent, transactional and idempotent on both
// authoritative backends, including an existing archive without the new key.
func TestMessageRawRevisionLegacyAndAtomicWrites(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "qa-raw@example.test")
	requirements.NoError(err)
	raw := []byte("Message-ID: <raw@example.test>\r\n\r\n[QA] Original")
	id, err := st.PersistMessage(&store.MessagePersistData{Message: linkageMessage(t, st, source.ID, "raw-revision"), RawMIME: raw})
	requirements.NoError(err)
	revision, err := st.MessageRawRevision(ctx)
	requirements.NoError(err)
	assertions.Equal(int64(1), revision)
	// Legacy archives need no body rewrite or cache rebuild to initialize.
	_, err = st.DB().ExecContext(t.Context(), `DELETE FROM archive_metadata WHERE key='message_raw_revision'`)
	requirements.NoError(err)
	requirements.NoError(st.InitSchema())
	revision, err = st.MessageRawRevision(ctx)
	requirements.NoError(err)
	assertions.Zero(revision)
	requirements.NoError(st.UpsertMessageRaw(id, raw))
	revision, err = st.MessageRawRevision(ctx)
	requirements.NoError(err)
	assertions.Zero(revision, "identical native bytes do not advance the raw counter")
	derived, err := st.DerivedDataRevision()
	requirements.NoError(err)
	changed := []byte("Message-ID: <raw@example.test>\r\n\r\n[QA] Replacement")
	requirements.NoError(st.UpsertMessageRaw(id, changed))
	revision, err = st.MessageRawRevision(ctx)
	requirements.NoError(err)
	assertions.Equal(int64(1), revision)
	afterDerived, err := st.DerivedDataRevision()
	requirements.NoError(err)
	assertions.Equal(derived, afterDerived)
	requirements.NoError(st.UpsertMessageRaw(id, changed))
	revision, err = st.MessageRawRevision(ctx)
	requirements.NoError(err)
	assertions.Equal(int64(1), revision)
	// A failed linkage write rolls bytes and the independent revision back.
	_, err = st.DB().ExecContext(t.Context(), `DROP TABLE email_linkage_facts`)
	requirements.NoError(err)
	requirements.Error(st.UpsertMessageRaw(id, raw))
	revision, err = st.MessageRawRevision(ctx)
	requirements.NoError(err)
	assertions.Equal(int64(1), revision)
	restored, err := st.GetMessageRaw(id)
	requirements.NoError(err)
	assertions.Equal(changed, restored)
}

// Legacy physical IDs and NULL types are native archive facts, not new IDs to
// allocate or renumber. Preparation must repair them behind its watermark.
func TestEmailLinkageBackfillLegacyTypesAndSignedIDs(t *testing.T) {
	r := require.New(t)
	a := assert.New(t)
	ctx := t.Context()
	st, _ := testutil.NewLegacyNullableEmailStore(t)
	source, err := st.GetOrCreateSource("gmail", "qa-legacy-prepare@example.test")
	r.NoError(err)
	conv, err := st.EnsureConversation(t.Context(), source.ID, "legacy", "[QA]")
	r.NoError(err)
	insert := `INSERT INTO messages(id,source_id,conversation_id,source_message_id,message_type,sent_at)`
	if st.IsPostgreSQL() {
		insert += ` OVERRIDING SYSTEM VALUE`
	}
	insert += ` VALUES (?,?,?,?,?,?)`
	for i, typ := range []any{nil, "", "EMAIL", "email", "chat"} {
		id := int64(i - 2)
		_, err = st.DB().ExecContext(t.Context(), st.Rebind(insert), id, source.ID, conv, fmt.Sprintf("legacy-%d", id), typ, "2026-01-01T12:00:00Z")
		r.NoError(err)
		if i != 3 {
			_, err = st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO message_raw(message_id,raw_data,raw_format,compression) VALUES (?,?,'mime',NULL)`), id, []byte(fmt.Sprintf("Message-ID: <legacy-%d@example.test>\r\nIn-Reply-To: <legacy-root@example.test>\r\n\r\n[QA]", id)))
			r.NoError(err)
		}
	}
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO email_linkage_checkpoints(source_id,extraction_version,last_message_id) VALUES (?,?,100)`), source.ID, mime.EmailLinkageVersion)
	r.NoError(err)
	before, err := st.DerivedDataRevision()
	r.NoError(err)
	for i := range 4 {
		result, err := st.BackfillEmailLinkage(ctx, source.ID, 1)
		r.NoError(err)
		a.Equal(1, result.Processed)
		a.Equal(1, result.Changed)
		a.Equal(int64(100), result.LastMessageID)
		a.Equal(i == 3, result.Done)
		facts, found, err := st.EmailLinkageEvidence(ctx, int64(i-2))
		r.NoError(err)
		r.True(found)
		if i == 3 {
			a.Equal("missing_raw", facts.Outcome)
		} else {
			a.Equal("complete", facts.Outcome)
		}
		seed, err := st.EmailWorkSeedForMessage(ctx, int64(i-2))
		r.NoError(err)
		a.Equal(int64(i-2), seed.AnchorMessageID)
	}
	_, found, err := st.EmailLinkageEvidence(ctx, 2)
	r.NoError(err)
	a.False(found, "non-email is excluded")
	again, err := st.BackfillEmailLinkage(ctx, source.ID, 1)
	r.NoError(err)
	a.True(again.Done)
	a.Zero(again.Processed)
	a.Zero(again.Changed)
	after, err := st.DerivedDataRevision()
	r.NoError(err)
	a.Equal(before+4, after)
}

func TestEmailLinkageBackfillHonorsScopedSource(t *testing.T) {
	r := require.New(t)
	a := assert.New(t)
	st := testutil.NewTestStore(t)
	owner, err := st.GetOrCreateSource("gmail", "qa-scoped-owner@example.test")
	r.NoError(err)
	other, err := st.GetOrCreateSource("gmail", "qa-scoped-other@example.test")
	r.NoError(err)
	id, err := st.PersistMessage(&store.MessagePersistData{Message: linkageMessage(t, st, other.ID, "excluded"), RawMIME: []byte("Message-ID: <excluded@example.test>\r\n\r\n[QA]")})
	r.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`DELETE FROM email_linkage_facts WHERE message_id=?`), id)
	r.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`DELETE FROM email_work_seeds WHERE live_message_id=?`), id)
	r.NoError(err)
	run, err := st.StartSync(owner.ID, "full")
	r.NoError(err)
	_, err = st.ScopedToSync(owner.ID, run).BackfillEmailLinkage(t.Context(), other.ID, 10)
	r.Error(err)
	_, found, err := st.EmailLinkageEvidence(t.Context(), id)
	r.NoError(err)
	a.False(found)
	_, err = st.EmailWorkSeedForMessage(t.Context(), id)
	r.ErrorIs(err, store.ErrEmailWorkAliasMissing)
	var count int
	r.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM email_linkage_checkpoints WHERE source_id=?`), other.ID).Scan(&count))
	a.Zero(count)
}

// linkageOutcome returns a message's outcome, or "pending" while it is NULL.
func linkageOutcome(t *testing.T, st *store.Store, id int64) string {
	t.Helper()
	var outcome *string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT email_linkage_outcome FROM messages WHERE id = ?`), id).Scan(&outcome))
	if outcome == nil {
		return "pending"
	}
	return *outcome
}

func linkageKeys(t *testing.T, st *store.Store, id int64) map[string][]string {
	t.Helper()
	rows, err := st.DB().QueryContext(t.Context(), st.Rebind(`SELECT kind, value FROM email_link_keys WHERE message_id = ? ORDER BY kind, value`), id)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	result := map[string][]string{}
	for rows.Next() {
		var kind, value string
		require.NoError(t, rows.Scan(&kind, &value))
		result[kind] = append(result[kind], value)
	}
	require.NoError(t, rows.Err())
	return result
}

func TestEmailLinkagePersistAndRawReplacement(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newAttrFixture(t, "gmail", "linkage@example.test")
	raw := "Message-ID: <Self@example.test>\r\nIn-Reply-To: <reply@example.test>\r\nReferences: <root@example.test> <reply@example.test>\r\n\r\nBody"
	id := f.persist(attrMail{raw: raw})
	assert.Equal("complete", linkageOutcome(t, f.st, id))
	assert.Equal(map[string][]string{"reply": {"reply@example.test"}, "reference": {"reply@example.test", "root@example.test"}}, linkageKeys(t, f.st, id))
	for range 2 {
		require.NoError(f.st.UpsertMessageRawWithFormat(id, []byte("In-Reply-To: <replacement@example.test>\r\n\r\n"), "mime"))
		assert.Equal(map[string][]string{"reply": {"replacement@example.test"}}, linkageKeys(t, f.st, id))
	}
	require.NoError(f.st.UpsertMessageRawWithFormat(id, []byte(`{"text":"chat"}`), "chat_json"))
	assert.Empty(linkageKeys(t, f.st, id))
	assert.Equal("unsupported_raw", linkageOutcome(t, f.st, id))
}

// Other message types have no linkage, so persisting one reads and writes nothing for it.
func TestEmailLinkageSkipsNonEmailWrites(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newAttrFixture(t, "imap", "chat@example.test")
	id, err := f.st.PersistMessageContext(t.Context(), &store.MessagePersistData{
		Message: &store.Message{SourceID: f.source.ID, ConversationID: f.conv, SourceMessageID: "chat-1", MessageType: "whatsapp"},
		RawMIME: []byte("In-Reply-To: <parent@example.test>\r\n\r\n"),
	})
	require.NoError(err)
	assert.Empty(linkageKeys(t, f.st, id))
	assert.Equal("pending", linkageOutcome(t, f.st, id), "the row is never derived or counted as pending work")
	require.NoError(f.st.UpsertMessageRawWithFormat(id, []byte(`{"text":"hi"}`), "chat_json"))
	assert.Equal("pending", linkageOutcome(t, f.st, id))
}

func TestEmailLinkageRepairCoverageAndScope(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newAttrFixture(t, "imap", "repair@example.test")
	other := newAttrFixtureOn(t, f.st, "imap", "other@example.test")
	raw := "In-Reply-To: <parent@example.test>\r\n\r\n"
	ids := make([]int64, 0, 5)
	for range 5 {
		ids = append(ids, f.persist(attrMail{raw: raw}))
	}
	outside := other.persist(attrMail{raw: raw})
	_, err := f.st.DB().ExecContext(t.Context(), `DELETE FROM email_link_keys`)
	require.NoError(err)
	_, err = f.st.DB().ExecContext(t.Context(), `UPDATE messages SET email_linkage_outcome = NULL`)
	require.NoError(err)
	_, err = f.st.DB().ExecContext(t.Context(), f.st.Rebind(`DELETE FROM message_raw WHERE message_id = ?`), ids[0])
	require.NoError(err)
	_, err = f.st.DB().ExecContext(t.Context(), f.st.Rebind(`UPDATE message_raw SET raw_data = ? WHERE message_id = ?`), []byte("corrupt zlib"), ids[1])
	require.NoError(err)
	_, err = f.st.DB().ExecContext(t.Context(), f.st.Rebind(`UPDATE message_raw SET raw_format = 'chat_json' WHERE message_id = ?`), ids[2])
	require.NoError(err)
	_, err = f.st.DB().ExecContext(t.Context(), f.st.Rebind(`UPDATE messages SET message_type = 'chat' WHERE id = ?`), ids[3])
	require.NoError(err)
	sum, err := f.st.RepairEmailLinkageContext(t.Context(), f.source.ID, nil)
	require.NoError(err)
	assert.EqualValues(4, sum.Scanned)
	assert.EqualValues(3, sum.Incomplete)
	for i, want := range []string{"missing_raw", "invalid_raw", "unsupported_raw", "pending", "complete"} {
		assert.Equal(want, linkageOutcome(t, f.st, ids[i]), i)
	}
	assert.Equal(map[string][]string{"reply": {"parent@example.test"}}, linkageKeys(t, f.st, ids[4]))
	assert.Equal("pending", linkageOutcome(t, f.st, outside), "another source stays pending")
	sum, err = f.st.RepairEmailLinkageContext(t.Context(), f.source.ID, nil)
	require.NoError(err)
	assert.Zero(sum.Scanned, "a second run finds nothing pending")
	sum, err = f.st.RepairEmailLinkageContext(t.Context(), other.source.ID, nil)
	require.NoError(err)
	assert.EqualValues(1, sum.Scanned)
}

// A key the column cannot hold must not fail the write: the email is marked
// unreadable instead, on persist and on repair, on SQLite and PostgreSQL.
func TestEmailLinkageControlBytesMarkInvalidHeaders(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newAttrFixture(t, "imap", "nul@example.test")
	raw := "In-Reply-To: <a\x00b@x.test> <ok@x.test>\r\n\r\n"
	id := f.persist(attrMail{raw: raw})
	assert.Equal("invalid_headers", linkageOutcome(t, f.st, id))
	assert.Equal(map[string][]string{"reply": {"ok@x.test"}}, linkageKeys(t, f.st, id))

	_, err := f.st.DB().ExecContext(t.Context(), f.st.Rebind(`DELETE FROM email_link_keys WHERE message_id = ?`), id)
	require.NoError(err)
	_, err = f.st.DB().ExecContext(t.Context(), f.st.Rebind(`UPDATE messages SET email_linkage_outcome = NULL WHERE id = ?`), id)
	require.NoError(err)
	sum, err := f.st.RepairEmailLinkageContext(t.Context(), f.source.ID, nil)
	require.NoError(err)
	assert.EqualValues(1, sum.Incomplete)
	assert.Equal("invalid_headers", linkageOutcome(t, f.st, id))
}

func TestEmailLinkageRepairResumesAtCommittedPage(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newAttrFixture(t, "imap", "pages@example.test")
	for i := range 501 {
		_, err := f.st.DB().ExecContext(t.Context(), f.st.Rebind(`INSERT INTO messages (source_id, conversation_id, source_message_id, message_type) VALUES (?, ?, ?, 'email')`), f.source.ID, f.conv, fmt.Sprintf("pending-%d", i))
		require.NoError(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	sum, err := f.st.RepairEmailLinkageContext(ctx, f.source.ID, func(store.EmailLinkageRepairSummary) { cancel() })
	require.ErrorIs(err, context.Canceled)
	assert.EqualValues(500, sum.Scanned)
	sum, err = f.st.RepairEmailLinkageContext(t.Context(), f.source.ID, nil)
	require.NoError(err)
	assert.EqualValues(1, sum.Scanned)
}

// Every sync asks for a source's pending emails, so once a source is derived
// the lookup must not scan it.
func TestEmailLinkagePendingLookupUsesPartialIndex(t *testing.T) {
	require := require.New(t)
	st := testutil.NewTestStore(t)
	if st.IsPostgreSQL() {
		t.Skip("EXPLAIN QUERY PLAN is SQLite-specific; the PostgreSQL index build is covered by the concurrent index tests")
	}
	f := newAttrFixtureOn(t, st, "mbox", "archive-1")
	for range 200 {
		f.persist(attrMail{raw: "In-Reply-To: <p@example.test>\r\n\r\nbody"})
	}
	_, err := st.DB().ExecContext(t.Context(), `ANALYZE`)
	require.NoError(err)
	rows, err := st.DB().QueryContext(t.Context(), `EXPLAIN QUERY PLAN `+store.EmailLinkagePendingQueryForTest, f.source.ID, 0, 500)
	require.NoError(err)
	defer func() { _ = rows.Close() }()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		require.NoError(rows.Scan(&id, &parent, &unused, &detail))
		plan = append(plan, detail)
	}
	require.NoError(rows.Err())
	assert.Contains(t, strings.Join(plan, "\n"), "idx_messages_email_linkage_pending")
}

func TestEmailLinkageDedupBackfillRefreshesSurvivor(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newAttrFixture(t, "imap", "dedup@example.test")
	survivor := f.persist(attrMail{})
	duplicate := f.persist(attrMail{raw: "In-Reply-To: <shared@example.test>\r\n\r\n"})
	require.Equal("pending", linkageOutcome(t, f.st, survivor))
	result, err := f.st.MergeDuplicates(t.Context(), survivor, []int64{duplicate}, "email-linkage")
	require.NoError(err)
	assert.Equal(1, result.RawMIMEBackfilled)
	assert.Equal("complete", linkageOutcome(t, f.st, survivor))
	assert.Equal(map[string][]string{"reply": {"shared@example.test"}}, linkageKeys(t, f.st, survivor))
}

func TestEmailLinkageSubsetPreservesKeys(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	if store.IsPostgresURL(os.Getenv("MSGVAULT_TEST_DB")) {
		t.Skip("subset copies SQLite files")
	}
	srcPath := filepath.Join(t.TempDir(), "source.db")
	st, err := store.Open(srcPath)
	require.NoError(err)
	t.Cleanup(func() { require.NoError(st.Close()) })
	require.NoError(st.InitSchemaContext(t.Context()))
	f := newAttrFixtureOn(t, st, "imap", "subset@example.test")
	id := f.persist(attrMail{raw: "In-Reply-To: <copied@example.test>\r\nReferences: <ancestor@example.test>\r\n\r\n"})
	dstDir := t.TempDir()
	_, err = store.CopySubset(t.Context(), srcPath, dstDir, 1, false)
	require.NoError(err)
	dst, err := store.Open(filepath.Join(dstDir, "msgvault.db"))
	require.NoError(err)
	t.Cleanup(func() { require.NoError(dst.Close()) })
	assert.Equal(linkageKeys(t, st, id), linkageKeys(t, dst, id))
	assert.Equal(linkageOutcome(t, st, id), linkageOutcome(t, dst, id))
}

// An archive from before the column: every email starts pending and the
// repair derives it.
func TestEmailLinkageSchemaUpgrade(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newAttrFixture(t, "imap", "upgrade@example.test")
	id := f.persist(attrMail{raw: "In-Reply-To: <retained@example.test>\r\n\r\n"})
	_, err := f.st.DB().ExecContext(t.Context(), `DROP TABLE email_link_keys`)
	require.NoError(err)
	_, err = f.st.DB().ExecContext(t.Context(), `DROP INDEX idx_messages_email_linkage_pending`)
	require.NoError(err)
	_, err = f.st.DB().ExecContext(t.Context(), `ALTER TABLE messages DROP COLUMN email_linkage_outcome`)
	require.NoError(err)
	_, err = f.st.DB().ExecContext(t.Context(), `UPDATE archive_metadata SET value = '10' WHERE key='schema_version'`)
	require.NoError(err)
	require.NoError(f.st.InitSchemaContext(t.Context()))
	assert.Equal("pending", linkageOutcome(t, f.st, id))
	sum, err := f.st.RepairEmailLinkageContext(t.Context(), f.source.ID, nil)
	require.NoError(err)
	assert.EqualValues(1, sum.Scanned)
	assert.Equal(map[string][]string{"reply": {"retained@example.test"}}, linkageKeys(t, f.st, id))
}

func TestEmailLinkageRepairOrdersMessageBeforeRawPG(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := requirePostgreSQLStore(t)
	f := newAttrFixtureOn(t, st, "imap", "ordering@example.test")
	id := f.persist(attrMail{sourceMsgKey: "ordered", raw: "In-Reply-To: <before@example.test>\r\n\r\n"})
	_, err := st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET email_linkage_outcome = NULL WHERE id = ?`), id)
	require.NoError(err)
	held, err := st.DB().BeginTx(t.Context(), nil)
	require.NoError(err)
	t.Cleanup(func() { _ = held.Rollback() })
	_, err = held.ExecContext(t.Context(), `SELECT id FROM messages WHERE id = $1 FOR UPDATE`, id)
	require.NoError(err)
	repairDone := make(chan error, 1)
	go func() { _, err := st.RepairEmailLinkageContext(t.Context(), f.source.ID, nil); repairDone <- err }()
	pid := waitForLockWait(t, st, "FROM messages WHERE id =", "repair must reach the held message row")
	assert.False(holdsRelationLock(t, st, pid, "message_raw"), "raw is not read until the message row is locked")
	persistDone := make(chan error, 1)
	go func() {
		_, err := st.PersistMessageContext(t.Context(), &store.MessagePersistData{Message: &store.Message{SourceID: f.source.ID, ConversationID: f.conv, SourceMessageID: "ordered", MessageType: "email"}, RawMIME: []byte("In-Reply-To: <after@example.test>\r\n\r\n")})
		persistDone <- err
	}()
	waitForLockWait(t, st, "UPDATE sources SET updated_at", "persist waits on repair's source gate")
	require.NoError(held.Commit())
	assertNoDeadlock(t, waitResult(t, repairDone, "linkage repair"))
	assertNoDeadlock(t, waitResult(t, persistDone, "concurrent persist"))
	assert.Equal(map[string][]string{"reply": {"after@example.test"}}, linkageKeys(t, st, id))
}
