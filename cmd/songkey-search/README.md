# Songkey search preview

New API serves `POST /v1/search` and the Streamable HTTP MCP endpoint `/mcp/search`. Both accept `Authorization: Bearer <Songkey API key>`. Clients discover the `web_search` tool on the MCP endpoint.

## Local or private deployment

Build the sidecar with `go build -o songkey-search ./cmd/songkey-search`. The production Dockerfile also includes `/songkey-search`. Run it as a separate process or as a container with that entry point.

- Set `SONGKEY_SEARCH_SOCKET` on both processes to the path of a shared Unix socket. Create its private directory with mode `0700` and run both processes with the same effective UID. The sidecar creates the socket with mode `0600`. For containers, share the socket directory with a volume. A supervisor can supply a private runtime directory and clean the socket on restart.
- Set `SONGKEY_SEARCH_USER_IDS` on New API to a comma-separated list of numeric account IDs. With no allowlist or socket, the search routes are disabled. Both endpoints authenticate on every request and reject accounts outside the list.
- Inject `SONGKEY_SEARCH_HIKARI_KEY` and `SONGKEY_SEARCH_SEARCHIX_KEY` into the sidecar secret environment only. Hikari serves Tavily first. Searchix serves Serper and backs up Tavily.
- For Exa on the Mac, set `SONGKEY_SEARCH_EXA_MCP_SCRIPT` to the existing Exa pool server script and run the sidecar where Node.js and that pool are available. A server deployment can instead set `SONGKEY_SEARCH_EXA_KEY` to a dedicated authorized Exa API key. Configure one Exa mode.
- Enable only upstreams authorized for the intended users. This preview limits each user to twelve search units per minute across HTTP and MCP. An explicit three-engine search costs three units. Search units are rate limits on the sidecar. They do not charge a New API balance. The sidecar logs upstream status and latency without recording search text or credentials.

Use `engine=auto` with `intent=recent` for recent facts, `intent=discovery` for semantic discovery, or omit intent for general searches. Explicit `exa`, `tavily`, and `serper` select an engine. `all` queries all three in parallel. `attempts` identifies the upstream and outcome, and `partial` is true when an engine in an `all` request fails. Results that match across engines list each engine.

```sh
curl -fsS https://key.bigsong.site/v1/search \
  -H "Authorization: Bearer $SONGKEY_API_KEY" \
  -H 'Content-Type: application/json' \
  --data '{"query":"Python ipaddress documentation","engine":"all","limit":3}'
```

To disable the preview, remove `SONGKEY_SEARCH_USER_IDS` from the gateway environment and restart New API. The search sidecar can then be stopped separately.
