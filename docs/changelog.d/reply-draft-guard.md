### Bug fixes

- A message keeps one reply draft per destination account. A second
  [`draft-reply`](cli-reference.md#draft-reply), from another assistant run
  or a retry, returns `draft_exists` with the existing draft instead of writing
  a competing one. With `--idempotency-key`, a retry after a lost response
  receives the draft that its first attempt created. `draft-delete` now clears
  an IMAP draft that another mail app already sent or deleted.
