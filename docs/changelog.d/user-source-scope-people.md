### Bug fixes

- People, organizations, identity match candidates, day entries, operation runs
  and index counters now follow the visible sources of a user, in lists, by ID,
  and as the filter of a search. A person whom an invisible source also mentions
  is hidden as a whole. Administrators see no change.
- The limit by source is not complete yet: participant names and numbers, links
  between participants, and some scores still come from the whole archive. Do
  not use a limited account for sources that must stay secret from its user. See
  [Users and visible sources](/docs/usage/users/#what-is-still-shared).
- Linking participants, accepting an identity match, the activity calendar and
  the relationship score need an identity that only visible sources mention.
- Participant search, completions, groups, relationships and filters use the
  visible participants of a linked identity, in what they match, show, sort by
  and page by. A curated name needs a person whom the user can see.
- A similar-message search needs a starting message the user can see.
- CardDAV reads, person merge history and task search now need an administrator.
  The web interface no longer asks for them when another user signs in.
- For a user with limited sources, a busy answer no longer names the running
  operation, and the semantic people search no longer reports index counts.
- A split that names a merge of another person, and a meeting context that names
  a message of an invisible source, now answer as if the record did not exist.
- A person merge without `If-Match` answers 428 before it looks for the person.
- A request that ends early no longer makes the next request of the same user
  fail for up to 30 seconds.
