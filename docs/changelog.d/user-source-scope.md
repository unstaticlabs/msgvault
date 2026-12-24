### Bug fixes

- A user limited to some sources no longer reads files, account names, totals
  or deletion batches of other sources through the API, CLI routes or MCP.
- A viewer or member MCP key bound to no user no longer reads the archive
  through `msgvault mcp --http`.
