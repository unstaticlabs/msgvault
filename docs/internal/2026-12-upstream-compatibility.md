# December upstream integration

The distribution integrates upstream `657e90244` (0.28.0 and later fixes) into
USL `0814b5cfc`, preserving both histories. The merge base was `d4dafaea88`.
This adds 762 upstream commits. The [downstream build guide](downstream-build.md)
owns the repository roles and the release procedure; the
[November record](2026-11-upstream-compatibility.md) describes the predecessor.

## Combined contracts

| Contract | Previous distribution | Upstream | Combined build |
|---|---|---|---|
| Completed archive schema | 32 | 72 | 73 |
| Rebuildable analytics cache | 36 | 46 | 47 |
| HTTP API | 3.45.0 | 5.114.0 | 5.115.0 |

Schema numbers of the two lines overlap by accident: the November build stamped
32 for upstream 31 plus the downstream tables. Migrations are keyed by the
`applied_migrations` ledger and idempotent DDL, not by the number, so an archive
at 32 runs every upstream step it lacks and keeps the downstream tables. The
downstream tables (`users`, `user_identities`, `user_sources`,
`email_linkage_facts`, `email_linkage_checkpoints`, `email_work_*`) are unchanged.
Setup is still the only migration owner. Cache 47 needs a real rebuild.
Rollback after the archive migrates needs the predecessor backup, not an older
image.

## Where upstream and downstream built the same thing

Upstream shipped native versions of several downstream features during the
quarter. The distribution prefers the native one when it preserves the outcome.

| Area | Resolution |
|---|---|
| Provider Inbox and read state | Upstream's `mailbox_state` dataset, `MailboxStateSelectSQL`, Microsoft observations and Provider Inbox filter replace the downstream label/IMAP expressions and the `inbox_state`/`read_state` columns in the messages cache. Message detail and list rows read the same projection (`store.providerMailboxStates`, `query/provider_state_detail.go`). IMAP read state now follows the Inbox copy; the downstream "malformed flags" rule is gone. |
| Email linkage index | Upstream's `email_link_keys` (`internal/mime/email_linkage.go`) lives beside the downstream work facts. The downstream extractor was renamed `EmailWorkLinkage` (`email_work_linkage.go`) so related-email handling keeps its own versioned evidence. Unifying the two stores is a follow-up. |
| Calendar instants and quota retry | Upstream's UTC normalisation, `calrecur.zoneEnd`/`civiltime` and Google Calendar retry replace the downstream equivalents. Occurrence expansion, coverage, source_ids and paging stay downstream. |
| Delegated agent reads | The `agentReadPermissions` map is replaced by `operationPolicies`. `read_operations` on the agent grant is derived from it. `list_calendar_events` and `list_calendar_occurrences` need `calendar.event.read` for delegated tokens; their calendar coverage also needs `search.read` and reads `unavailable` without it. New upstream API operations start administrator-only in `operationMinimumRole` until each is reviewed for per-user source scoping. |
| Rate limits | Upstream's configurable limiter replaces the fixed 20/40 per IP. Anonymous and login traffic is 10/20 per IP. Authenticated callers get 100/200 per credential, and the credential is the identity: each named API key, each acting user behind a service key, each OIDC access token (issuer and subject), each session, agent grant and remote client has its own bucket. Configuration requires every API key to have a name and the server key is named too, so no real credential falls back to the shared `owner` bucket. Loopback requests with any authenticated mode are exempt. Set `rate_limit_rps = 20` and `rate_limit_burst = 40` to restore the former per-IP budget. |
| `archive_message` | A provider mailbox change, so it keeps the fork's contract: administrators only, `--allow-mailbox-writes` and the daemon's `[inbox_archive] remote_enabled = true`, all required. Delegated MCP sessions are not offered it at all: `delegatedMCPServeOptions` wires no `InboxArchiver`, so neither the grant nor the flag exposes it, as on the fork's main. Loosening that is the owner's decision. Delegated CLI and API calls need the `message.archive` grant and `remote_enabled`. |
| Per-user source scope | The scoped principal boundary covers conversation and task routes, message inline parts, files and attachment bytes, accounts, schedules, identities, collections, statistics, import jobs and deletion batches; the sidecar passes an unbound non-administrator caller's own credential to the daemon. People, organizations, match candidates, day entries, operation history, visual status, settings and the seed of a similar-message search follow it too (`scopedRecordOperations` and `requireVisibleReference` in `internal/api/people_visibility.go`); identity links, match decisions, activity calendars and relationship scores need a wholly visible identity (`ScopedIdentity`); a person that a hidden source also mentions is hidden as a whole. CardDAV reads, person merge history and task search record no source and need an administrator. A keyless daemon enforces no user scope. |
| MCP `query_sql` failures | Upstream's mapping replaces the downstream one; recognised daemon codes still reach the client in `error.data.code`. |
| Drafts | Gmail and IMAP draft edits use the combined rich/forward builder (`BuildRichIMAPDraftReplacement`); upstream's Gmail forward support replaces the downstream IMAP-only forward restriction. |
| Document attachment search | Removed upstream (Docbank owns it); the downstream plumbing is removed with it. |

## Preserved downstream behaviour

Named roles and OIDC sessions, per-user source visibility, Pocket ID sign-in,
the MCP sidecar bearer path, related-email work items with handling and local
assertions, saved view recovery, exact-message Inbox archiving and
`archive_from_inbox`, the Saved views workspace, calendar occurrence tools
(`list_calendar_occurrences`, coverage, paging), rich draft editing, Linux
release companion ordering and the downstream installer and release workflows.
Both calendar tools exist: `list_calendar_events` (upstream) and
`list_calendar_occurrences` (downstream, same route).

## Cache and migration effect on an existing archive

First start runs setup: upstream's migrations (ledger-keyed) and the unchanged
downstream tables, then stamps schema 73. Original message bytes, attachments,
users, source grants, Saved Views and local work assertions are not rewritten.
Stored Gmail snippets are: migration `gmail_snippet_unescape_v1` unescapes the
HTML entities Gmail's API returned (for example `&#39;`, `&amp;`, and
double-encoded `&amp;amp;`) in batches of 1000 up to the highest message ID at
upgrade, resuming after an interruption. Rows synced afterwards are already
unescaped.

### What the migration deletes

Upstream retired its document-text pipeline, and `dropDocumentIndex` removes it
from the archive in one maintenance transaction: 21 tables
(`document_extraction_ranges`, `document_vector_publications`,
`document_vector_build_progress`, `document_vector_generations`,
`document_vector_consents`, `document_vector_provider_usage`,
`document_chunk_spans`, `document_chunks`, `document_units`,
`document_extraction_heads`, `document_extraction_claims`,
`document_extraction_conversions`, `document_extractions`,
`document_extraction_rebuild_targets`, `document_extraction_rebuilds`,
`document_provider_consents`, `document_extraction_profiles`,
`document_occurrences`, `document_index_state`, `document_extraction_runs`,
`document_embedding_runs`), the `document_chunks_fts` index, its triggers, the
`document-index/v1` attachment-change consumer and the `document_text` people
sweep cursors. That is the OCR and extracted text of documents, their chunks and
vectors, extraction profiles, provider consents and provider usage history. The
original documents and attachments stay in the archive, but this derived text,
the consents and the usage history are not kept. The text can be extracted again
with the new processing, which asks for its own consent. Take a backup before the
first start if the old extraction or its usage history matters.

The analytics cache (47) rebuilds once; its mailbox state is a
separate dataset, so cached `inbox_state` and `read_state` columns in messages
disappear. IMAP membership changes still force a complete rebuild because
related-email delivery facts read them. Archives with a message of ID 0 keep
their own mailbox row (the placeholder row uses the lowest 64-bit ID).

## Merging and deployment

Merging this pull request to `main` publishes the image
`ghcr.io/unstaticlabs/msgvault:latest`. Nothing in this repository deploys it: the
archive migrates only when an operator starts the new image, so take the backup
above first. A host that tracks `latest` automatically (for example a watcher
outside this repository) would pick it up, so check for one before merging.

## Evidence and limits

See the pull request for the commands and results. Windows-only code
(`providercredentials`, `carddav`, the OAuth lock tests) was merged by reading
and cross-compiled, not executed. The downstream copy of the OAuth shared
credential test was replaced by upstream's equivalent.
