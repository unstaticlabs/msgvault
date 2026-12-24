package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// ErrReplyDraftNotFound reports that msgvault keeps no draft replying to the parent.
var ErrReplyDraftNotFound = errors.New("no managed reply draft")

// imapDraftInMailboxSQL reports, for an imap_drafts row d, whether the archive
// still holds the managed UID in its mailbox.
const imapDraftInMailboxSQL = `EXISTS (
				SELECT 1 FROM imap_message_memberships mm
				WHERE mm.source_id = d.source_id AND mm.message_id = d.current_message_id
				  AND mm.mailbox = d.current_mailbox
				  AND mm.uidvalidity = d.current_uidvalidity AND mm.uid = d.current_uid
			  )`

// LiveReplyDraftIDContext returns the managed draft that msgvault keeps on
// sourceID as the reply to parentID, or ErrReplyDraftNotFound. When older
// duplicates exist, it returns the one whose current message is newest.
//
// A Gmail draft keeps its Gmail ID when someone edits it in Gmail, and
// msgvault can still adopt or delete it, so it counts until msgvault discards
// it. An IMAP client saves an edit under a new UID. Once sync sees the managed
// UID leave its mailbox, msgvault can neither edit nor delete the draft, so it
// no longer counts, even when sync links a new UID to the same message. When
// sync cannot see it leave, for example because it skips the Drafts folder, the
// draft counts until draft-delete finds the UID gone on the server.
func (s *Store) LiveReplyDraftIDContext(ctx context.Context, sourceID, parentID int64) (string, error) {
	var draftID string
	err := s.db.QueryRowContext(ctx, `
		SELECT draft_id FROM (
			SELECT d.draft_id, d.current_message_id
			FROM imap_drafts d
			JOIN messages m ON m.id = d.current_message_id
			WHERE d.source_id = ? AND d.discarded_at IS NULL AND m.reply_to_message_id = ?
			  AND `+imapDraftInMailboxSQL+`
			UNION ALL
			SELECT d.draft_id, d.current_message_id
			FROM gmail_drafts d
			JOIN messages m ON m.id = d.current_message_id
			WHERE d.source_id = ? AND d.discarded_at IS NULL AND m.reply_to_message_id = ?
		) live
		ORDER BY current_message_id DESC
		LIMIT 1
	`, sourceID, parentID, sourceID, parentID).Scan(&draftID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrReplyDraftNotFound
	}
	if err != nil {
		return "", fmt.Errorf("find reply draft for message %d: %w", parentID, err)
	}
	return draftID, nil
}

// IMAPDraftInMailboxContext reports whether the archive still holds the managed
// draft's current UID in its mailbox. It is false once sync saw the UID leave.
func (s *Store) IMAPDraftInMailboxContext(ctx context.Context, draftID string) (bool, error) {
	var present bool
	err := s.db.QueryRowContext(ctx,
		`SELECT `+imapDraftInMailboxSQL+` FROM imap_drafts d WHERE d.draft_id = ?`, draftID).Scan(&present)
	if errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("draft %q: %w", draftID, ErrIMAPDraftNotFound)
	}
	if err != nil {
		return false, fmt.Errorf("check mailbox of IMAP draft %q: %w", draftID, err)
	}
	return present, nil
}

// ReplyDraftIDForKey derives the draft ID that a draft-reply idempotency key
// reserves for one parent on one destination source, so a retry finds the
// draft its first attempt created. It has the shape of a generated draft ID.
func ReplyDraftIDForKey(sourceID, parentID int64, key string) string {
	sum := sha256.Sum256([]byte("msgvault draft-reply\x00" + strconv.FormatInt(sourceID, 10) +
		"\x00" + strconv.FormatInt(parentID, 10) + "\x00" + key))
	return "draft-" + hex.EncodeToString(sum[:16])
}

// ReplyDraftIDWithAttachments extends the ID of a keyed draft with the
// archived attachments its request named, in any order: digests of their row
// IDs, of their content hashes, and of files, which has one entry for each with
// the content hash, a NUL and the name. The ID then records the request, and
// later edits of the draft do not change it.
func ReplyDraftIDWithAttachments(keyedID string, attachmentIDs []int64, files []string) string {
	if len(attachmentIDs) == 0 {
		return keyedID
	}
	return keyedID + "-" + attachmentIDsDigest(attachmentIDs) + "-" + digest(contentHashes(files)) + "-" + digest(files)
}

// ReplyDraftHasAttachments reports whether the request that created the keyed
// draft draftID named the same files: the same content, with the same row IDs
// or the same names. The row IDs decide when files is nil, or when an older
// version created the draft and recorded the IDs only.
func ReplyDraftHasAttachments(draftID, keyedID string, attachmentIDs []int64, files []string) bool {
	if len(attachmentIDs) == 0 {
		return draftID == keyedID
	}
	recorded := strings.Split(strings.TrimPrefix(strings.TrimPrefix(draftID, keyedID), "-"), "-")
	sameRows := recorded[0] == attachmentIDsDigest(attachmentIDs)
	if len(recorded) < 3 || files == nil {
		return sameRows
	}
	return recorded[1] == digest(contentHashes(files)) && (sameRows || recorded[2] == digest(files))
}

func contentHashes(files []string) []string {
	hashes := make([]string, len(files))
	for i, file := range files {
		hashes[i], _, _ = strings.Cut(file, "\x00")
	}
	return hashes
}

func attachmentIDsDigest(ids []int64) string {
	hash := sha256.New()
	for _, id := range slices.Sorted(slices.Values(ids)) {
		hash.Write([]byte(strconv.FormatInt(id, 10) + "\x00"))
	}
	return hex.EncodeToString(hash.Sum(nil)[:8])
}

func digest(values []string) string {
	hash := sha256.New()
	for _, value := range slices.Sorted(slices.Values(values)) {
		hash.Write([]byte(value + "\x00"))
	}
	return hex.EncodeToString(hash.Sum(nil)[:8])
}

// ReplyDraftForKeyContext returns the draft that a request with this key
// created, whichever attachments it named, or ErrReplyDraftNotFound.
func (s *Store) ReplyDraftForKeyContext(ctx context.Context, sourceID int64, keyedID string) (string, error) {
	var draftID string
	err := s.db.QueryRowContext(ctx, `
		SELECT draft_id FROM (
			SELECT draft_id FROM imap_drafts WHERE source_id = ? AND (draft_id = ? OR draft_id LIKE ?)
			UNION ALL
			SELECT draft_id FROM gmail_drafts WHERE source_id = ? AND (draft_id = ? OR draft_id LIKE ?)
		) keyed
		ORDER BY draft_id
		LIMIT 1
	`, sourceID, keyedID, keyedID+"-%", sourceID, keyedID, keyedID+"-%").Scan(&draftID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrReplyDraftNotFound
	}
	if err != nil {
		return "", fmt.Errorf("find reply draft for an idempotency key: %w", err)
	}
	return draftID, nil
}
