---
title: Users and Visible Sources
description: Let several people use one archive, each seeing only the accounts bound to them.
---

One msgvault archive can serve several people. Each person is a **user**;
users have a role (`viewer`, `member`, or `admin`) and a set of **visible
sources** — the accounts whose messages they may read. Administrators see
every source; everyone else reads the messages of the sources an administrator
bound to them, and a user with no bound source sees no messages at all.

!!! warning "The limit by source is not complete yet"
    Some values come from the whole archive, as
    [What is still shared](#what-is-still-shared) lists. Do not use a limited
    account to keep a source secret from its user: keep such a source in a
    separate archive.

## What is scoped and what is shared

Visibility applies to the reads derived from messages: search in every
mode, Explore, aggregates, message and conversation detail, files and
attachment bytes, the text views, statistics, document search, visual search,
source status, and the MCP tools. A message or file from an invisible source
is *not found*.

It also applies to what names or counts a source:

- account lists, the sync schedule, confirmed identities and collections list
  only visible sources; a collection with no visible source is not listed, and
  the last error of a schedule that also syncs an invisible source is left out;
- statistics add up visible sources only, without the archive-wide database
  size, vector totals or analytics cache totals;
- a request that must wait for a running operation learns only that the archive
  is busy, not which operation runs;
- import jobs, and deletion batches bound to one source, follow that source; a
  user with limited sources does not see a batch that names no source.

It applies to people and to what is derived from them:

- a user with limited sources sees a **person** when at least one visible source
  mentions them and no other source does. A profile, its facts, its history and
  its activity merge everything known about a person, without the source of
  each value, so a person that an invisible source also mentions is *not found*
  as a whole. The same rule covers search, the directory, completions, tiers,
  messaging routes, relationships and the person network, and a request that
  names a person in its body or its query;
- an **organization** is hidden when it employs, or employed, a person the user
  cannot see. An organization with no employment on record stays visible. A
  directory search matches the names of visible organizations only;
- an **identity** is a participant with everything linked to it. A user links or
  unlinks participants, and accepts a match, only when no invisible source
  mentions the identity. The activity calendar needs the same;
- a **participant** is one address or number, and is visible when a visible
  source mentions it. Of an identity that is visible in part, the user sees the
  visible participants only: their names, addresses and activity, under the ID of
  the smallest of them. Search, completions and groups match those values, and
  order and page the results by them. A curated name appears, and matches a
  search, only when the user can see the person it belongs to. Any other
  participant is *not found*, also when it is linked to a visible one, and a
  filter on it matches nothing;
- an **identity match candidate** is visible when every source and both sides
  behind it are visible. A match with an address-book card names no source and
  is hidden;
- the **relationship temperature** compares the people of the visible sources
  only, in people lists, searches, profiles and the activity calendar, so it can
  differ from the temperature that an administrator reads. A confirmed address
  of a visible account counts as the owner, and an address that only an
  invisible account confirms is a correspondent. Transcripts count as one
  meeting when the visible sources join them: a choice that names a transcript or
  an event of an invisible source neither joins nor separates them. Completions show no temperature to
  a user with limited sources;
- a **day entry** linked to a person the user cannot see is hidden;
- **operation history** lists only the sync runs of visible sources. Indexing,
  enrichment and address-book runs cover the whole archive and are left out;
- the visual index status reports the state of the index without its counters,
  and the settings page leaves out the settings that select accounts, chats or
  channels;
- a **similar-message search** needs a visible message to start from.

These reads record no source and need an administrator: CardDAV connections,
books, runs, conflicts and publications; the history of person merges; and task
search in a connected task service. The web interface leaves these blocks out, or
says that they are for administrators, when another user signs in.

## What is still shared

Some parts of the archive are shared between users on purpose, or are not yet
partitioned by source:

- the names, addresses and numbers of a participant that a visible source
  mentions: the archive keeps one record for each participant, whichever source
  supplied its values;
- the links between participants, which decide what belongs to one identity. Two
  visible participants stay one identity when an invisible one joins them;
- the order of the semantic people search: the text of a person profile holds
  the names of linked people and organizations, and these names can influence
  the order;
- the existence of a partly visible identity: its activity calendar answers as
  absent, although some of its messages are visible;
- changed rights: a new role or a new set of sources can take up to 30 seconds
  to apply;
- attachment blobs, which are content-addressed and deduplicated across
  sources: a user reads a blob when any visible source holds it;
- Saved Views, which are definitions, not results — running one applies the
  caller's visibility;
- vocabularies and service state: attribute definitions, relationship types,
  communication services, the other settings, and the state of the analytics
  cache and of a connected task service;
- `POST /api/v1/query`, which stays administrator-only because arbitrary SQL
  cannot be confined.

The text views (`/api/v1/text/*`) filter to one source at a time: a user who
sees several sources passes `source_id`; a user who sees one gets it by
default.

Visibility is enforced by a daemon that requires credentials. A daemon without
`[server].api_key` treats every local request as the administrator and ignores
named keys and acting users.

## Where users come from

- **Single sign-on** creates a user on first login (see
  [`[auth.oidc]`](/docs/configuration/#authoidc)); the role follows the
  provider's groups at each login.
- **Named API keys** act as a user when the key names one:

  ```toml
  [[auth.api_keys]]
  name = "reporting"
  key_env = "MSGVAULT_KEY_REPORTING"
  role = "viewer"
  user = "alice@example.com"   # the key sees Alice's sources
  ```

  A non-administrator key without a `user` sees no source, both at the daemon
  and through `msgvault mcp --http`. The MCP listener presents such a key to the
  daemon as it is, so a key that only the listener's own configuration knows is
  refused there; configure it at the daemon too.
- **Services acting for a user.** `msgvault mcp --http` authenticates to
  the daemon with its own key and forwards the signed-in person in the
  `X-Msgvault-On-Behalf-Of` header. The daemon honours that header only from
  an admin key configured with `on_behalf_of = true`; the request then runs
  with the named user's role and visibility. Give the sidecar such a key
  instead of `[server].api_key`.

  When the sidecar verified the person itself — an identity-provider access
  token — it also sends `X-Msgvault-On-Behalf-Of-Identity`: the provider
  account (issuer and subject), the display name, and the role it derived
  from the provider's groups. The daemon records that as a sign-in, exactly
  like a browser login: a person it has never seen becomes a user on their
  first MCP call, bound to the provider account a later web sign-in matches,
  and a role the provider changed since is refreshed. A key bound to a `user`
  asserts no identity, because it verified nobody.

  This is a trust boundary. Only a key marked `on_behalf_of` can make the
  daemon create or update a user, and such a key is already an
  administrator, so the assertion grants the sidecar nothing it could not do
  on its own; keep that key out of every other process. The daemon refuses an
  assertion it cannot parse, one without a provider account, or one with an
  unknown role, and it never revives a disabled user. Without the assertion —
  an older sidecar, or a key without `on_behalf_of` — the daemon still
  refuses a person it does not know, and the MCP client shows an
  `acting_user_refused` error asking them to sign in to the Web UI once; that
  first sign-in creates the user.

## Binding sources to users

Administrators bind sources from Settings → Users in the Web UI, from the
CLI, or through the API:

```bash
msgvault user list
msgvault user sources alice@example.com --set 1,3     # source IDs from `msgvault list-accounts`
msgvault user disable alice@example.com
msgvault user enable alice@example.com
```

| Endpoint | Purpose |
|---|---|
| `GET /api/v1/users` | Users with their role, standing, and bound `source_ids` |
| `PUT /api/v1/users/{id}/sources` | Replace the bound sources (`{"source_ids": [1, 3]}`) |
| `PATCH /api/v1/users/{id}` | Disable or re-enable (`{"disabled": true}`) |

A binding change reaches live sessions, keys, and tokens within thirty
seconds; a change made through the API or the Web UI applies immediately. A
disabled user cannot sign in, and keys or tokens acting as that user stop
working.
