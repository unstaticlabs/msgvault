### Bug fixes

- People, organizations, identity match candidates, day entries, operation runs
  and index counters now follow the visible sources of a user, in lists, by ID,
  and as the filter of a search. A person whom an invisible source also mentions
  is hidden as a whole. Administrators see no change.
- Linking participants, accepting an identity match, the activity calendar and
  the relationship score need an identity that only visible sources mention.
- Participant search, completions, groups, relationships and filters use the
  visible participants of a linked identity only, in what they match, show and
  sort by.
- A similar-message search needs a starting message the user can see.
- CardDAV reads, person merge history and task search now need an administrator.
  The web interface no longer asks for them when another user signs in.
- A request that ends early no longer makes the next request of the same user
  fail for up to 30 seconds.
