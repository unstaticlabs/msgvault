### Upgrade notes

- Draft results of the MCP tools leave out raw email text above 64 KiB and set `raw_mime_omitted` or `candidate_content_omitted`. To get the full text, run `msgvault draft-get <draft-id> --json` on the command line.
