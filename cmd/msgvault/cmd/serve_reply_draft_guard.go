package cmd

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
)

const (
	draftIdempotencyKeyFlag = "idempotency-key"
	// maxDraftIdempotencyKeyBytes matches msgvault's other idempotency keys.
	maxDraftIdempotencyKeyBytes = 128
	draftReplyStatusReplayed    = "replayed"
	draftReplyStatusExists      = "draft_exists"
	// draftStatusKeyConflict reports a key that an earlier request used with
	// other attachments.
	draftStatusKeyConflict = "idempotency_conflict"
	// draftStatusAlreadyAbsent reports a delete that found the provider draft gone.
	draftStatusAlreadyAbsent = "already_absent"
)

func validDraftIdempotencyKey(key string) bool {
	return key != "" && len(key) <= maxDraftIdempotencyKeyBytes && utf8.ValidString(key) &&
		strings.IndexFunc(key, func(r rune) bool { return !unicode.IsPrint(r) }) < 0
}

// settleKeyedReply answers a request whose idempotency key an earlier request
// used, without a provider write. The same files replay the earlier draft: the
// same row IDs even if a file left the archive or has a new name, or new row IDs
// whose files have the same content and names. Other files are a conflict. With
// settled false and no error the key is unused, and the returned ID is the one
// the new draft takes; it is empty, for a generated ID, when the request has no
// key.
func (a *storeAPIAdapter) settleKeyedReply(
	ctx context.Context,
	target draftReplyTarget,
	asJSON bool,
	emit func(api.CLIRunEvent) error,
) (string, bool, error) {
	if target.idempotencyKey == "" {
		return "", false, nil
	}
	keyedID := store.ReplyDraftIDForKey(target.source.ID, target.parent.ID, target.idempotencyKey)
	earlierID, err := a.store.ReplyDraftForKeyContext(ctx, target.source.ID, keyedID)
	if errors.Is(err, store.ErrReplyDraftNotFound) {
		return store.ReplyDraftIDWithAttachments(keyedID, target.attachmentIDs, target.attachmentFiles), false, nil
	}
	if err != nil {
		return "", false, draftReplyError("draft_read_failed", err)
	}
	files := target.attachmentFiles
	if files == nil {
		if files, err = a.requestedDraftFiles(ctx, target); err != nil {
			return "", false, err
		}
	}
	show, gone, err := a.loadReplyDraft(ctx, target.source, earlierID, target.grant)
	switch {
	case err != nil:
		return "", false, draftReplyError("draft_read_failed", err)
	case show != nil && !store.ReplyDraftHasAttachments(earlierID, keyedID, target.attachmentIDs, files):
		_ = show(emit, cliStreamStderr, draftStatusKeyConflict, asJSON)
		return "", false, draftReplyError(draftStatusKeyConflict, errors.New("an earlier request used this idempotency key with other attachments"))
	case gone:
		if show != nil {
			_ = show(emit, cliStreamStderr, "draft_discarded", asJSON)
		}
		return "", false, draftReplyError("draft_discarded", errors.New("the draft created under this idempotency key was deleted or left its mailbox"))
	case show == nil:
		return "", false, errReplyDraftExists()
	}
	if err := show(emit, cliStreamStdout, draftReplyStatusReplayed, asJSON); err != nil {
		return "", false, draftReplyError("output_failed", err)
	}
	return "", true, nil
}

// requestedDraftFiles identifies the files a request names, or returns nil when
// the caller cannot attach every one of them now.
func (a *storeAPIAdapter) requestedDraftFiles(ctx context.Context, target draftReplyTarget) ([]string, error) {
	files := make([]string, len(target.attachmentIDs))
	for i, id := range target.attachmentIDs {
		attachment, err := a.findDraftAttachment(ctx, id, target.grant, target.source.ID)
		if _, refused := errors.AsType[*draftAttachmentRefusedError](err); refused || err == nil && attachment.ContentHash == "" {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if target.grant != nil && !target.grant.HasPermission(agentgrant.PermissionVerificationRead) {
			readable, err := a.grantAttachesFile(ctx, target.grant, attachment)
			if err != nil || !readable {
				return nil, err
			}
		}
		files[i] = draftFileIdentity(attachment.ContentHash, draftFileName(attachment.Filename))
	}
	return files, nil
}

// grantAttachesFile applies the check that loadDraftAttachments applies to the
// content of a file. A file that cannot be read cannot be attached.
func (a *storeAPIAdapter) grantAttachesFile(ctx context.Context, grant *agentgrant.Grant, attachment query.AttachmentInfo) (bool, error) {
	content, err := a.readDraftAttachment(ctx, attachment)
	if err != nil {
		return false, nil //nolint:nilerr // the row IDs decide without the file
	}
	readable, err := api.GrantReadsAttachment(ctx, a, grant, content, attachment)
	if err != nil {
		return false, draftReplyError("attachment_read_failed", err)
	}
	return readable, nil
}

// reserveReplyDraft keeps a parent message to one managed reply draft on each
// source. The caller holds the source's sync execution lock, so two requests
// cannot both find the message free.
//
// A retry that repeats an earlier request's key is settled first. Otherwise an
// existing reply draft refuses the request with draft_exists. A delegated
// caller that draft-get would refuse receives only the error code. The
// returned ID is the one of settleKeyedReply.
func (a *storeAPIAdapter) reserveReplyDraft(
	ctx context.Context,
	target draftReplyTarget,
	asJSON bool,
	emit func(api.CLIRunEvent) error,
) (string, bool, error) {
	if target.parent == nil || target.forward {
		return "", false, nil
	}
	draftID, settled, err := a.settleKeyedReply(ctx, target, asJSON, emit)
	if settled || err != nil {
		return "", settled, err
	}
	existingID, err := a.store.LiveReplyDraftIDContext(ctx, target.source.ID, target.parent.ID)
	if errors.Is(err, store.ErrReplyDraftNotFound) {
		return draftID, false, nil
	}
	if err != nil {
		return "", false, draftReplyError("draft_read_failed", err)
	}
	if show, _, err := a.loadReplyDraft(ctx, target.source, existingID, target.grant); err == nil && show != nil {
		_ = show(emit, cliStreamStderr, draftReplyStatusExists, asJSON)
	}
	return "", false, errReplyDraftExists()
}

func errReplyDraftExists() error {
	return draftReplyError(draftReplyStatusExists, errors.New("the parent already has a managed reply draft on this source"))
}

// replyDraftNextStep names the command that frees the message for another
// reply. A pending IMAP operation refuses draft-delete until draft-recover
// settles it; a Gmail draft-delete settles its own pending operation.
func replyDraftNextStep(draftID string, revision int64, recoverFirst bool) string {
	if recoverFirst {
		return fmt.Sprintf("an edit or delete is unfinished; settle it with 'msgvault draft-recover %s --revision %d'", draftID, revision)
	}
	return fmt.Sprintf("read or edit this draft; to free the message for a new reply, run 'msgvault draft-delete %s --revision %d', "+
		"which deletes the draft or, if it was already sent or deleted, clears its record", draftID, revision)
}

// loadReplyDraft reads the managed draft draftID on source, returning
// store.ErrReplyDraftNotFound when the source holds no such draft. show emits
// the draft as draft-get does, without its content. It is nil when grant may
// not read the draft, for example one from a sender outside the grant. gone
// reports a draft that msgvault discarded or that sync saw leave its mailbox.
func (a *storeAPIAdapter) loadReplyDraft(
	ctx context.Context,
	source *store.Source,
	draftID string,
	grant *agentgrant.Grant,
) (show func(emit func(api.CLIRunEvent) error, stream, status string, asJSON bool) error, gone bool, err error) {
	if source.SourceType == "gmail" {
		draft, err := a.store.GetGmailDraftContext(ctx, draftID)
		if errors.Is(err, store.ErrGmailDraftNotFound) {
			return nil, false, store.ErrReplyDraftNotFound
		}
		if err != nil {
			return nil, false, err
		}
		if draft.SourceID != source.ID {
			return nil, false, fmt.Errorf("draft %q belongs to source %d", draftID, draft.SourceID)
		}
		if !a.replyDraftReadable(ctx, grant, draft.SourceID, draft.CurrentMessageID) {
			return nil, draft.DiscardedAt != nil, nil
		}
		show = func(emit func(api.CLIRunEvent) error, stream, status string, asJSON bool) error {
			output := gmailDraftLifecycleOutputWithoutMessage(draft, status, nil, nil)
			if status == draftReplyStatusExists {
				output.NextStep = replyDraftNextStep(draft.DraftID, draft.Revision, false)
			}
			return emitGmailDraftLifecycleOutput(emit, stream, draftLifecycleIntent{JSON: asJSON, MetadataOnly: true}, output)
		}
		return show, draft.DiscardedAt != nil, nil
	}
	draft, err := a.store.GetIMAPDraftContext(ctx, draftID)
	if errors.Is(err, store.ErrIMAPDraftNotFound) {
		return nil, false, store.ErrReplyDraftNotFound
	}
	if err != nil {
		return nil, false, err
	}
	if draft.SourceID != source.ID {
		return nil, false, fmt.Errorf("draft %q belongs to source %d", draftID, draft.SourceID)
	}
	present, err := a.store.IMAPDraftInMailboxContext(ctx, draftID)
	if err != nil {
		return nil, false, err
	}
	gone = draft.DiscardedAt != nil || !present
	if !a.replyDraftReadable(ctx, grant, draft.SourceID, draft.CurrentMessageID) {
		return nil, gone, nil
	}
	show = func(emit func(api.CLIRunEvent) error, stream, status string, asJSON bool) error {
		output := draftLifecycleMetadata(draft, status, nil, nil)
		if draft.DiscardedAt == nil && !present {
			output.Lifecycle = draftLifecycleAbsent
		}
		if status == draftReplyStatusExists {
			output.NextStep = replyDraftNextStep(draft.DraftID, draft.Revision, draft.Pending != nil)
		}
		return emitDraftLifecycleOutput(emit, stream, draftLifecycleIntent{JSON: asJSON, MetadataOnly: true}, output)
	}
	return show, gone, nil
}

// replyDraftReadable reports whether draft-get would show the draft to the
// caller. The owner has no grant and reads every draft.
func (a *storeAPIAdapter) replyDraftReadable(ctx context.Context, grant *agentgrant.Grant, sourceID, currentMessageID int64) bool {
	if grant == nil {
		return true
	}
	_, err := a.authorizeDelegatedDraftLifecycle(ctx, draftLifecycleIntent{Operation: api.CLIRunDraftGetCommand}, grant, sourceID, currentMessageID)
	return err == nil
}
