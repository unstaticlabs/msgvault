# Upstream 0.29.0 integration

The distribution integrates upstream release `v0.29.0` (`ad49e24f7`) into USL
`889063c1c`. The merge keeps both histories. The merge base was `657e90244`, so
this adds 136 upstream commits. The [December record](2026-12-upstream-compatibility.md)
describes the predecessor, and its resolutions stay in force. The
[downstream build guide](downstream-build.md) owns the release procedure.

## Combined contracts

| Contract | Previous distribution | Upstream | Combined build |
|---|---|---|---|
| Completed archive schema | 73 | 73 | 74 |
| Rebuildable analytics cache | 47 | 47 | 48 |
| HTTP API | 5.118.0 | 5.122.0 | 5.123.0 |

The two lines gave the same numbers to different content, so each combined
number is one above both. For the API versions 5.115.0 to 5.118.0, the
repository keeps the contract markers of the distribution. A client that needs
an upstream 5.115 to 5.122 feature must ask for 5.123.0.

The rule for the next number: take the highest number of both lines, plus one,
and never use a number again. Never open an archive of this distribution at
schema 74 with a pure upstream build that also uses 74: upstream gave that number
to different content after `v0.29.0`. The
[version number rules](../development.md#version-numbers-in-this-distribution)
apply to all three contracts.

## Archive migration from schema 73 to 74

The migration adds four indexes. It changes no table and rewrites no row.

| Index | Table |
|---|---|
| `idx_imap_message_memberships_message` | `imap_message_memberships` |
| `idx_reactions_participant` | `reactions` |
| `idx_visual_publications_current_token` | `visual_publications` |
| `idx_visual_publications_pending_token` | `visual_publications` |

The vector stores do not change, so no embedding is computed again. The
analytics cache rebuilds once.

Measured on made-up archives with 52,000 messages, 15,000 attachments, 104,000
mailbox memberships and 85,000 visual publications, on an Apple silicon laptop:

| Step | SQLite | PostgreSQL 18 |
|---|---|---|
| First `msgvault database migrate` | less than 4 s | less than 2 s |
| Second run | less than 0.1 s | 0.1 s |
| Full analytics cache build, with the daemon start | about 9 s | not measured |

A stopped migration is safe to run again. On SQLite the archive stayed at 73
with none of the indexes. On PostgreSQL a stopped run left valid indexes and one
invalid index at version 73, and the next run replaced the invalid one. The rows
were the same after each run. `TestSchemaVersion74UpgradeResumesAfterInterruption`
keeps this behaviour for both databases.

## Rollback

A binary for schema 73 refuses an archive at schema 74 and changes nothing in
it. The normal rollback is to restore the backup from before the upgrade and to
start the predecessor image. Restore the analytics cache too, or let the old
binary build it again.

### Emergency only: set the version marker back

Do not use this way for a normal rollback. It exists for the case where the
backup can't be restored, and it is valid only for the step from 74 to 73.

**Do not use it if the new build synced a Parcel source.** The new build writes
Parcel records in version 2, and the old build reads version 1 only. The old
build then refuses these records. Restore the backup.

If no Parcel source was synced after the upgrade, stop the daemon, make a copy
of the archive, and set the marker back in the copy, never in the original:

```sql
UPDATE archive_metadata SET value = '73' WHERE key = 'schema_version';
```

The predecessor binary opened such a copy of the made-up archive on SQLite and
on PostgreSQL, and on SQLite it built its own cache 47 again. That archive had no
Parcel source. The four indexes stay and do no harm.

## New read paths and their visibility

| Path | Rule in this build |
|---|---|
| `POST /api/v1/mail-sign-in/reconnect` and `/callback` | Administrators only. The web interface shows **Reconnect** to administrators only. |
| `needs_sign_in` in source status | Part of a source row, and the list has only visible sources. |
| `recipients` and `attachment_count` in message rows | Fields of a message that already passed the source check. |
| Fast search on live SQLite after a dedup hide or undo | Same source filter as the cached search. |
| Messaging routes of merged chats and chats found by sender | Source filter on the chats and on the page cursor. |
| Exact label filter | One more condition on a query that is already limited. |
| Explore entry pages up to 5,000 rows | Same limited query, with a larger page. |
| Field labels and values in a person merge review | Person merge history stays for administrators only. |
| Answer to a read that waits for a backup freeze | Names the operation for administrators only. |
| `deletion mark-missing` and the Beeper copy repair | Command runs, for administrators only. |

Upstream moved the API routes to one table for the whole process. The
distribution's own routes use the same table now. The order of the checks for
one request is: role, write permission, backup gate, record visibility, handler.
A caller without the right to a route gets the refusal before it waits.

## What is left

The upstream branch `main` was 196 commits ahead of `v0.29.0` at commit
`1fd3a40be` on 2026-12-24. Those commits have no upstream release. They add six
archive schema versions, a second implementation of rich IMAP drafts, and
changes to account merge, which overlap the distribution's own work. Integrate
them in a separate step, at the next upstream release.

Neither `v0.29.0` nor that commit lets an assistant attach an archived file to a
reply draft. `draft_reply` takes text only. `draft_forward` keeps the attachments
of the forwarded message.
