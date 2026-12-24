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
	"go.kenn.io/msgvault/internal/store"
)

const (
	draftIdempotencyKeyFlag = "idempotency-key"
	// maxDraftIdempotencyKeyBytes matches msgvault's other idempotency keys.
	maxDraftIdempotencyKeyBytes = 128
	draftReplyStatusReplayed    = "replayed"
)

func validDraftIdempotencyKey(key string) bool {
	return key != "" && len(key) <= maxDraftIdempotencyKeyBytes && utf8.ValidString(key) &&
		strings.IndexFunc(key, func(r rune) bool { return !unicode.IsPrint(r) }) < 0
}

// reserveReplyDraft keeps a parent message to one managed reply draft on each
// destination source. It runs under the source's execution lock, which every
// draft write and sync on that source holds, so two requests cannot both pass
// it and reach the provider.
//
// A retry that repeats an earlier request's key receives the draft that
// request created, which settles the request without a provider write.
// Otherwise an existing reply draft refuses the request with draft_exists. A
// delegated caller that draft-get would refuse receives only the error code.
// The returned ID is the one the new draft takes; it is empty, for a
// generated ID, when the request has no key.
func (a *storeAPIAdapter) reserveReplyDraft(
	ctx context.Context,
	target draftReplyTarget,
	asJSON bool,
	emit func(api.CLIRunEvent) error,
) (string, bool, error) {
	if target.parent == nil || target.forward {
		return "", false, nil
	}
	var draftID string
	if target.idempotencyKey != "" {
		draftID = store.ReplyDraftIDForKey(target.source.ID, target.parent.ID, target.idempotencyKey)
		show, discarded, err := a.loadReplyDraft(ctx, target.source, draftID, target.grant)
		switch {
		case errors.Is(err, store.ErrReplyDraftNotFound):
			// No earlier request used this key.
		case err != nil:
			return "", false, draftReplyError("draft_read_failed", err)
		case discarded:
			if show != nil {
				_ = show(emit, cliStreamStderr, "draft_discarded", asJSON)
			}
			return "", false, draftReplyError("draft_discarded", errors.New("the draft created under this idempotency key was deleted"))
		case show == nil:
			return "", false, errReplyDraftExists()
		default:
			if err := show(emit, cliStreamStdout, draftReplyStatusReplayed, asJSON); err != nil {
				return "", false, draftReplyError("output_failed", err)
			}
			return "", true, nil
		}
	}
	existingID, err := a.store.LiveReplyDraftIDContext(ctx, target.source.ID, target.parent.ID)
	if errors.Is(err, store.ErrReplyDraftNotFound) {
		return draftID, false, nil
	}
	if err != nil {
		return "", false, draftReplyError("draft_read_failed", err)
	}
	if show, _, err := a.loadReplyDraft(ctx, target.source, existingID, target.grant); err == nil && show != nil {
		_ = show(emit, cliStreamStderr, "draft_exists", asJSON)
	}
	return "", false, errReplyDraftExists()
}

func errReplyDraftExists() error {
	return draftReplyError("draft_exists", errors.New("the parent already has a managed reply draft on this source"))
}

// loadReplyDraft reads the managed draft draftID on source, returning
// store.ErrReplyDraftNotFound when the source holds no such draft. show emits
// the draft as draft-get does, without its content. It is nil when grant may
// not read the draft, for example one from a sender outside the grant.
func (a *storeAPIAdapter) loadReplyDraft(
	ctx context.Context,
	source *store.Source,
	draftID string,
	grant *agentgrant.Grant,
) (show func(emit func(api.CLIRunEvent) error, stream, status string, asJSON bool) error, discarded bool, err error) {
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
	if !a.replyDraftReadable(ctx, grant, draft.SourceID, draft.CurrentMessageID) {
		return nil, draft.DiscardedAt != nil, nil
	}
	show = func(emit func(api.CLIRunEvent) error, stream, status string, asJSON bool) error {
		output := draftLifecycleMetadata(draft, status, nil, nil)
		return emitDraftLifecycleOutput(emit, stream, draftLifecycleIntent{JSON: asJSON, MetadataOnly: true}, output)
	}
	return show, draft.DiscardedAt != nil, nil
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
