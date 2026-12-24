### Bug fixes

- A user limited to some sources no longer reads people, organizations, identity
  match candidates, day entries, operation runs or index counters that come from
  other sources. A person whom an invisible source also mentions is hidden as a
  whole. Administrators see no change.
- A similar-message search needs a starting message the user can see.
- CardDAV reads, person merge history and task search now need an administrator.
- A request that ends early no longer makes the next request of the same user
  fail for up to 30 seconds.
