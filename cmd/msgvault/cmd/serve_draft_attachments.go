package cmd

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	stdmime "mime"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/attachmentstore"
	imaplib "go.kenn.io/msgvault/internal/imap"
	msgmime "go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
)

const (
	draftAttachFlag           = "attach"
	draftRemoveAttachmentFlag = "remove-attachment"
	// maxAttachedDraftBytes is Gmail's published maximum for a draft message,
	// MIME encoding included. IMAP drafts use it too, so one oversized request
	// cannot fill the daemon's memory; an IMAP server's own lower APPENDLIMIT
	// still applies when the draft is appended.
	maxAttachedDraftBytes = 36_700_160
)

// draftAttachmentRefusedError refuses a request over an attachment it names. The
// message reaches the caller, so it holds no file name and no stored content.
type draftAttachmentRefusedError struct{ message string }

func (e *draftAttachmentRefusedError) Error() string { return e.message }

func refuseDraftAttachment(code, format string, args ...any) error {
	return draftReplyError(code, &draftAttachmentRefusedError{message: fmt.Sprintf(format, args...)})
}

// explainDraftAttachmentRefusal emits the guidance of an attachment refusal
// and returns err unchanged.
func explainDraftAttachmentRefusal(emit func(api.CLIRunEvent) error, asJSON bool, err error) error {
	if refusal, ok := errors.AsType[*draftAttachmentRefusedError](err); ok {
		emitDraftHint(emit, asJSON, err.Error(), refusal.message)
	}
	return err
}

func parseDraftAttachmentID(name, value string) (int64, error) {
	id, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	if err != nil || id <= 0 {
		return 0, draftReplyError("invalid_args", fmt.Errorf("--%s must be a positive attachment ID", name))
	}
	return id, nil
}

// withAttachmentLease keeps attachment maintenance from moving archived files
// while run reads or stores them.
func (a *storeAPIAdapter) withAttachmentLease(ctx context.Context, needed bool, run func(context.Context) error) error {
	if !needed {
		return run(ctx)
	}
	return runWithAttachmentMutation(ctx, a.attachmentMaintenance, run)
}

// findDraftAttachment returns the archived attachment id when the caller may
// read it through the attachment routes. A delegated caller may also attach
// only from the mailbox that holds the draft: a grant that reads two
// mailboxes does not let an agent move a file from one into the other. Every
// refusal is the same, so none tells whether the attachment exists.
func (a *storeAPIAdapter) findDraftAttachment(ctx context.Context, id int64, grant *agentgrant.Grant, sourceID int64) (query.AttachmentInfo, error) {
	unavailable := draftAttachmentUnavailable(id, grant)
	if grant != nil {
		source, err := a.store.GetSourceByIDContext(ctx, sourceID)
		if err != nil {
			return query.AttachmentInfo{}, unavailable
		}
		ref := draftSourceRef(source)
		selected, ok := grant.MatchingSource(ref)
		if !ok || !grant.Allows(agentgrant.PermissionAttachmentRead, ref) {
			return query.AttachmentInfo{}, unavailable
		}
		ctx = sourcescope.WithIncomingSenders(ctx, map[int64][]string{sourceID: selected.IncomingSenderKeys})
	}
	attachment, err := query.NewEngine(a.store.DB(), a.store.IsPostgreSQL()).GetAttachment(ctx, id)
	if err != nil {
		return query.AttachmentInfo{}, draftReplyError("attachment_read_failed", err)
	}
	if attachment == nil || grant != nil && attachment.SourceID != sourceID {
		return query.AttachmentInfo{}, unavailable
	}
	return *attachment, nil
}

func draftAttachmentUnavailable(id int64, grant *agentgrant.Grant) error {
	if grant != nil {
		return refuseDraftAttachment("attachment_unavailable", "Attachment %d is unknown or not available to this token. "+
			"The token needs attachment.read, and it can attach only files it can read in the mailbox that holds the draft.", id)
	}
	return refuseDraftAttachment("attachment_unavailable", "Attachment %d is unknown or not available to you.", id)
}

// loadDraftAttachments reads the archived attachments a request names, after
// it checked access to all of them. kept lists the files that stay in the
// draft and base its size without the new files.
func (a *storeAPIAdapter) loadDraftAttachments(
	ctx context.Context,
	ids []int64,
	grant *agentgrant.Grant,
	sourceID int64,
	kept []store.AttachmentRef,
	base int,
) ([]imaplib.ForwardAttachment, []store.AttachmentRef, error) {
	found := make([]query.AttachmentInfo, len(ids))
	for i, id := range ids {
		attachment, err := a.findDraftAttachment(ctx, id, grant, sourceID)
		if err != nil {
			return nil, nil, err
		}
		found[i] = attachment
	}
	present := make(map[string]bool, len(kept)+len(ids))
	for _, ref := range kept {
		present[strings.ToLower(ref.ContentHash)] = true
	}
	size := int64(base)
	for i := range found {
		hash := strings.ToLower(found[i].ContentHash)
		if hash == "" {
			return nil, nil, refuseDraftAttachment("attachment_unreadable", "The archive does not hold the file of attachment %d.", ids[i])
		}
		if present[hash] {
			return nil, nil, refuseDraftAttachment("duplicate_attachment", "Attachment %d is a file that the draft already has or that the request names twice.", ids[i])
		}
		present[hash] = true
		encoded := max(found[i].Size, 0)
		if !strings.HasPrefix(strings.ToLower(found[i].MimeType), "message/rfc822") {
			encoded = encoded / 57 * 78 // base64 lines; an attached message keeps its bytes
		}
		size += encoded
	}
	if size > maxAttachedDraftBytes {
		return nil, nil, draftTooLarge()
	}
	files := make([]imaplib.ForwardAttachment, len(found))
	refs := make([]store.AttachmentRef, len(found))
	for i, attachment := range found {
		content, err := a.readDraftAttachment(ctx, attachment)
		if err != nil {
			if a.logger != nil {
				a.logger.Warn("read archived attachment for a draft", "attachment_id", attachment.ID, "error", err)
			}
			return nil, nil, refuseDraftAttachment("attachment_unreadable", "The archived file of attachment %d is missing or damaged.", attachment.ID)
		}
		readable, err := api.GrantReadsAttachment(ctx, a, grant, content, attachment)
		if err != nil {
			return nil, nil, draftReplyError("attachment_read_failed", err)
		}
		if !readable {
			return nil, nil, draftAttachmentUnavailable(attachment.ID, grant)
		}
		files[i] = draftAttachmentPart(attachment, content)
		if err := imaplib.ValidateForwardAttachment(files[i]); err != nil {
			return nil, nil, refuseDraftAttachment("unrepresentable_attachment", "Attachment %d cannot be written in an email without a change to it.", attachment.ID)
		}
		hash := strings.ToLower(attachment.ContentHash)
		path := attachment.StoragePath
		if path == "" {
			path = hash[:2] + "/" + hash
		}
		refs[i] = store.AttachmentRef{
			Filename: files[i].Filename, StoragePath: path, ContentHash: hash, State: attachmentpolicy.StateStored,
		}
	}
	return files, refs, nil
}

func draftTooLarge() error {
	return refuseDraftAttachment("message_too_large", "The draft with its attachments is larger than %d bytes, the limit for one email draft.", maxAttachedDraftBytes)
}

// readDraftAttachment reads an archived file and checks it against its hash.
func (a *storeAPIAdapter) readDraftAttachment(ctx context.Context, attachment query.AttachmentInfo) ([]byte, error) {
	var reader io.ReadCloser
	err := os.ErrNotExist
	if a.attachmentMaintenance != nil && a.attachmentMaintenance.blob != nil {
		reader, _, err = a.attachmentMaintenance.blob.OpenStream(ctx, attachment.ContentHash)
	}
	if errors.Is(err, os.ErrNotExist) && a.config != nil {
		reader, _, _, _, err = attachmentstore.OpenLooseCandidates(a.config.AttachmentsDir(), attachment.ContentHash,
			func() ([]string, error) { return []string{attachment.StoragePath}, nil })
	}
	if err != nil {
		return nil, err
	}
	content, err := io.ReadAll(io.LimitReader(reader, maxAttachedDraftBytes+1))
	if err := errors.Join(err, reader.Close()); err != nil {
		return nil, err
	}
	digest := sha256.Sum256(content)
	if len(content) == 0 || !strings.EqualFold(hex.EncodeToString(digest[:]), attachment.ContentHash) {
		return nil, errors.New("archived file does not match its catalog hash")
	}
	return content, nil
}

// draftAttachmentPart describes an archived file as an ordinary attachment. A
// type that would change the bytes on the way, such as text in a legacy
// charset or an email with bare LF line ends, becomes a plain binary type.
func draftAttachmentPart(attachment query.AttachmentInfo, content []byte) imaplib.ForwardAttachment {
	mediaType, _, err := stdmime.ParseMediaType(attachment.MimeType)
	if err != nil || strings.HasPrefix(mediaType, "multipart/") || strings.HasPrefix(mediaType, "text/") && !utf8.Valid(content) {
		mediaType = "application/octet-stream"
	}
	part := imaplib.ForwardAttachment{Filename: draftFileName(attachment.Filename), ContentType: mediaType, Disposition: "attachment", Content: content}
	if mediaType == "message/rfc822" && imaplib.ValidateForwardAttachment(part) != nil {
		part.ContentType = "application/octet-stream"
	}
	return part
}

// draftFileName returns the name that an archived file gets in a draft.
func draftFileName(name string) string {
	name = strings.TrimSpace(name[strings.LastIndexAny(name, `/\`)+1:])
	if name == "" {
		return "attachment"
	}
	return name
}

// draftFileIdentity names one file of a request for an idempotency key.
func draftFileIdentity(contentHash, name string) string {
	return strings.ToLower(contentHash) + "\x00" + name
}

// attachArchivedFiles adds the archived attachments in ids to a new draft
// before any write, and records their catalog rows on target.
func (a *storeAPIAdapter) attachArchivedFiles(ctx context.Context, target *draftReplyTarget, draft imaplib.ReplyDraft, ids []int64) (imaplib.ReplyDraft, error) {
	if len(ids) == 0 {
		return draft, nil
	}
	files, refs, err := a.loadDraftAttachments(ctx, ids, target.grant, target.source.ID, nil, len(draft.Raw))
	if err != nil {
		return draft, err
	}
	draft, err = editDraftFiles(draft, nil, files)
	if err != nil {
		return draft, err
	}
	writes, err := prepareIMAPDraftAttachmentWrites(ctx, draft.Parsed, refs)
	if err != nil {
		return draft, draftReplyError("unrepresentable_attachment", err)
	}
	target.attachmentWrites = &writes
	target.attachmentFiles = make([]string, len(refs))
	for i, ref := range refs {
		target.attachmentFiles[i] = draftFileIdentity(ref.ContentHash, ref.Filename)
	}
	return draft, nil
}

func editDraftFiles(draft imaplib.ReplyDraft, remove []string, add []imaplib.ForwardAttachment) (imaplib.ReplyDraft, error) {
	if len(remove)+len(add) == 0 {
		return draft, nil
	}
	edited, err := imaplib.EditDraftAttachments(draft, remove, add)
	if errors.Is(err, imaplib.ErrDraftAttachmentFixed) {
		return draft, refuseDraftAttachment("attachment_not_removable", "A file to remove is part of the formatted text, for example an inline image. Remove it in your mail app.")
	}
	if err != nil {
		return draft, draftReplyError("unrepresentable_attachment", err)
	}
	if len(add) > 0 && len(edited.Raw) > maxAttachedDraftBytes {
		return draft, draftTooLarge()
	}
	return edited, nil
}

// buildDraftEdit renders the message that a draft-edit request asks for. Files
// stay unless the request removes them. The returned rows own the files of the
// replacement: those of the current message plus the ones the request adds.
func (a *storeAPIAdapter) buildDraftEdit(
	ctx context.Context,
	intent draftLifecycleIntent,
	grant *agentgrant.Grant,
	sourceID, currentMessageID int64,
	currentRaw []byte,
) (imaplib.ReplyDraft, []store.AttachmentRef, error) {
	replacement, err := imaplib.BuildRichIMAPDraftReplacement(currentRaw, intent.Body, intent.BodyHTML, time.Now(), "")
	if err != nil {
		return imaplib.ReplyDraft{}, nil, draftReplyError("invalid_draft", err)
	}
	refs, err := a.store.MessageMIMEAttachmentsContext(ctx, currentMessageID)
	if err != nil {
		return imaplib.ReplyDraft{}, nil, draftReplyError("draft_read_failed", err)
	}
	if len(intent.Attach)+len(intent.RemoveAttachments) > 0 {
		kept := slices.Clone(refs)
		var remove []string
		for _, id := range intent.RemoveAttachments {
			index := slices.IndexFunc(kept, func(ref store.AttachmentRef) bool { return ref.ID == id })
			key := ""
			if index >= 0 {
				key = draftAttachmentPartKey(replacement.Parsed, kept[index], remove)
			}
			if key == "" {
				return imaplib.ReplyDraft{}, nil, refuseDraftAttachment("attachment_not_in_draft",
					"The draft has no attachment %d at this revision. Read the current attachment IDs with draft-get.", id)
			}
			remove = append(remove, key)
			kept = slices.Delete(kept, index, index+1)
		}
		// Remove first, so the size check counts only the files that stay.
		if replacement, err = editDraftFiles(replacement, remove, nil); err != nil {
			return imaplib.ReplyDraft{}, nil, err
		}
		files, added, err := a.loadDraftAttachments(ctx, intent.Attach, grant, sourceID, kept, len(replacement.Raw))
		if err != nil {
			return imaplib.ReplyDraft{}, nil, err
		}
		if replacement, err = editDraftFiles(replacement, nil, files); err != nil {
			return imaplib.ReplyDraft{}, nil, err
		}
		refs = slices.Concat(kept, added)
	}
	if imaplib.IsGeneratedForward(replacement.Raw) {
		if _, err := prepareIMAPDraftAttachmentWrites(ctx, replacement.Parsed, refs); err != nil {
			return imaplib.ReplyDraft{}, nil, draftReplyError("invalid_draft", err)
		}
	}
	return replacement, refs, nil
}

// draftAttachmentPartKey finds the MIME part that ref describes and that taken
// does not hold yet.
func draftAttachmentPartKey(parsed *msgmime.Message, ref store.AttachmentRef, taken []string) string {
	key := ""
	for _, part := range parsed.Attachments {
		if !strings.EqualFold(part.ContentHash, ref.ContentHash) || slices.Contains(taken, part.PartKey) {
			continue
		}
		if part.PartKey == ref.SourcePartKey {
			return part.PartKey
		}
		if key == "" && textutil.EnsureUTF8(part.Filename) == ref.Filename {
			key = part.PartKey
		}
	}
	return key
}

// draftAttachmentWrites returns the catalog rows of a replacement message, or
// nil when it has no files. A generated forward needs a retained row for each
// file. Any other draft may hold files that only a mail app or an interrupted
// edit put there, so a file without a row is stored from the message itself.
func (a *storeAPIAdapter) draftAttachmentWrites(ctx context.Context, replacement imaplib.ReplyDraft, refs []store.AttachmentRef) ([]store.AttachmentWrite, error) {
	if imaplib.IsGeneratedForward(replacement.Raw) {
		return prepareIMAPDraftAttachmentWrites(ctx, replacement.Parsed, refs)
	}
	if len(replacement.Parsed.Attachments) == 0 {
		return nil, nil
	}
	return a.storedDraftAttachmentWrites(replacement, refs)
}

func (a *storeAPIAdapter) storedDraftAttachmentWrites(replacement imaplib.ReplyDraft, refs []store.AttachmentRef) ([]store.AttachmentWrite, error) {
	parts := slices.Clone(replacement.Parsed.Attachments)
	for i := range parts {
		parts[i].Filename = textutil.EnsureUTF8(parts[i].Filename)
	}
	stored := slices.DeleteFunc(slices.Clone(refs), func(ref store.AttachmentRef) bool { return !isStoredAttachmentRef(ref) })
	return gmailObservedAttachmentWrites(a.config, parts, stored)
}

// recoveredDraftAttachmentWrites is draftAttachmentWrites for a replacement
// that an interrupted edit left behind. The files that edit added have no row
// on the current message, so they are stored from the recorded replacement.
func (a *storeAPIAdapter) recoveredDraftAttachmentWrites(ctx context.Context, replacement imaplib.ReplyDraft, currentMessageID int64) ([]store.AttachmentWrite, error) {
	refs, err := a.store.MessageMIMEAttachmentsContext(ctx, currentMessageID)
	if err != nil {
		return nil, err
	}
	writes, err := a.draftAttachmentWrites(ctx, replacement, refs)
	if err != nil {
		return a.storedDraftAttachmentWrites(replacement, refs)
	}
	return writes, nil
}

// sameDraftFiles reports whether two messages carry the same files.
func sameDraftFiles(left, right *msgmime.Message) bool {
	files := func(message *msgmime.Message) []string {
		var names []string
		for _, part := range message.Attachments {
			names = append(names, part.ContentHash+" "+textutil.EnsureUTF8(part.Filename))
		}
		slices.Sort(names)
		return names
	}
	return slices.Equal(files(left), files(right))
}

// checkPublishedDraftFiles checks that a retry asks for the attachments of an
// edit that the archive already published.
func (a *storeAPIAdapter) checkPublishedDraftFiles(ctx context.Context, intent draftLifecycleIntent, grant *agentgrant.Grant, sourceID, currentMessageID int64) error {
	if len(intent.Attach)+len(intent.RemoveAttachments) == 0 {
		return nil
	}
	refs, err := a.store.MessageMIMEAttachmentsContext(ctx, currentMessageID)
	if err != nil {
		return draftReplyError("draft_read_failed", err)
	}
	mismatch := draftReplyError("pending_operation", errors.New("retry must use the attachments of the already published edit"))
	for _, id := range intent.RemoveAttachments {
		if slices.ContainsFunc(refs, func(ref store.AttachmentRef) bool { return ref.ID == id }) {
			return mismatch
		}
	}
	for _, id := range intent.Attach {
		attachment, err := a.findDraftAttachment(ctx, id, grant, sourceID)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(refs, func(ref store.AttachmentRef) bool { return strings.EqualFold(ref.ContentHash, attachment.ContentHash) }) {
			return mismatch
		}
	}
	return nil
}

// draftAttachmentOutput is one file of a managed draft. The ID is the one
// draft-edit removes; it changes with each revision. A file without one is in
// the message only, so draft-edit keeps it but cannot remove it.
type draftAttachmentOutput struct {
	ID       int64  `json:"attachment_id,omitzero"`
	Filename string `json:"filename"`
	MimeType string `json:"mime_type"`
	Size     int64  `json:"size"`
}

func (a *storeAPIAdapter) draftAttachmentList(ctx context.Context, messageID int64, raw []byte) ([]draftAttachmentOutput, error) {
	refs, err := a.store.MessageMIMEAttachmentsContext(ctx, messageID)
	if err != nil {
		return nil, fmt.Errorf("list managed draft attachments: %w", err)
	}
	var files []draftAttachmentOutput
	for _, ref := range refs {
		files = append(files, draftAttachmentOutput{ID: ref.ID, Filename: ref.Filename, MimeType: ref.MimeType, Size: int64(ref.Size)})
	}
	parsed, err := msgmime.Parse(raw)
	if err != nil {
		return files, nil //nolint:nilerr // the archive rows stay readable without the raw message
	}
	for _, part := range parsed.UndeclaredFiles {
		files = append(files, draftAttachmentOutput{Filename: textutil.EnsureUTF8(part.Filename), MimeType: part.ContentType, Size: int64(part.Size)})
	}
	return files, nil
}

func draftAttachmentText(files []draftAttachmentOutput) string {
	if len(files) == 0 {
		return ""
	}
	var text strings.Builder
	text.WriteString("attachments:\n")
	for _, file := range files {
		id, name := "-", "(no name)"
		if file.ID != 0 {
			id = strconv.FormatInt(file.ID, 10)
		}
		if file.Filename != "" {
			name = textutil.SanitizeTerminal(file.Filename)
		}
		fmt.Fprintf(&text, "  %s %s (%s, %d bytes)\n", id, name, textutil.SanitizeTerminal(file.MimeType), file.Size)
	}
	return text.String()
}

// matchForwardAttachmentRef prefers the first unused keyed row with the part's
// metadata, then a keyless legacy row. Part keys are not compared: a forward
// numbers its parts differently from the message its rows came from.
func matchForwardAttachmentRef(part msgmime.Attachment, refs []store.AttachmentRef, used []bool) int {
	named, legacy := -1, -1
	for i, ref := range refs {
		if !strings.EqualFold(ref.ContentHash, part.ContentHash) {
			continue
		}
		if ref.SourcePartKey != "" {
			// Keyed rows record one occurrence each, with its own Content-ID.
			if !used[i] && ref.Filename == part.Filename && ref.ContentID == part.ContentID {
				return i
			}
			continue
		}
		// Keyless legacy rows are unique per hash, keep only the first part's
		// metadata and may lack a Content-ID, so one may back several identical parts.
		if named < 0 && ref.Filename == part.Filename && (ref.ContentID == "" || ref.ContentID == part.ContentID) {
			named = i
		}
		if legacy < 0 {
			legacy = i
		}
	}
	if named >= 0 {
		return named
	}
	return legacy
}

// prepareIMAPDraftAttachmentWrites binds generated MIME occurrences to the
// catalog references that already own their bytes. A hash by itself never
// creates a new catalog reference.
func prepareIMAPDraftAttachmentWrites(ctx context.Context, parsed *msgmime.Message, refs []store.AttachmentRef) ([]store.AttachmentWrite, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if parsed == nil {
		return nil, errors.New("parse generated draft before preparing attachments")
	}
	writes := make([]store.AttachmentWrite, 0, len(parsed.Attachments))
	used := make([]bool, len(refs))
	for _, part := range parsed.Attachments {
		if part.Size == 0 {
			continue // sync stores no row for an empty part
		}
		refIndex := matchForwardAttachmentRef(part, refs, used)
		if refIndex < 0 {
			return nil, fmt.Errorf("generated attachment %q (%s) has no retained catalog reference", part.Filename, part.PartKey)
		}
		ref := refs[refIndex]
		used[refIndex] = true
		if ref.State != "" && ref.State != attachmentpolicy.StateStored {
			return nil, fmt.Errorf("attachment %q is %s", ref.Filename, ref.State)
		}
		writes = append(writes, attachmentWriteFromRef(part, ref))
	}
	return writes, nil
}

func isStoredAttachmentRef(ref store.AttachmentRef) bool {
	return ref.StoragePath != "" &&
		(ref.State == "" || ref.State == attachmentpolicy.StateStored) &&
		ref.SkipReason == ""
}

func attachmentWriteFromRef(part msgmime.Attachment, ref store.AttachmentRef) store.AttachmentWrite {
	role, roleSource := store.AttachmentRoleFromMIME(part.Disposition, part.IsInline, part.ContentID)
	return store.AttachmentWrite{
		Filename:      part.Filename,
		MIMEType:      part.ContentType,
		StoragePath:   ref.StoragePath,
		ContentHash:   strings.ToLower(ref.ContentHash),
		Size:          int64(part.Size),
		MediaType:     ref.MediaType,
		Width:         ref.Width,
		Height:        ref.Height,
		DurationMS:    ref.DurationMS,
		Metadata:      ref.Metadata,
		Role:          role,
		RoleSource:    roleSource,
		SourcePartKey: part.PartKey,
		ContentID:     part.ContentID,
		State:         ref.State,
		SkipReason:    ref.SkipReason,
	}
}
