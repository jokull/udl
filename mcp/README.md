# UDL Media Admin MCP

Private, administrator-grade MCP tools for UDL, Plex, downloads and shadow libraries.

## Endpoint

- Streamable HTTP: `https://<your-host>/mcp`
- Health: `https://<your-host>/healthz`
- Authentication: `Authorization: Bearer <token>`

Set the public address with `UDL_MCP_PUBLIC_URL` in the LaunchAgent. It also sets which host and
origin the server accepts, and defaults to localhost. Keep the real address out of this repository.

The bearer token is stored in macOS Keychain under service `udl-mcp-token`, account `jokull`.
It is never stored in this repository or in the LaunchAgent.

## Security boundary

- The server binds only to `127.0.0.1`; Caddy provides public TLS.
- Every command is an explicit argv allowlist; no shell command tool exists.
- Imports are restricted to `/Volumes/Plex/downloads`.
- Raw NZB downloads go to `/Volumes/Plex/downloads/nzb-manual`.
- Destructive MCP tools are annotated and all calls are appended to
  `~/.local/state/udl-mcp/audit.jsonl`.
- Request bodies are capped at 128 KiB and command output at 1 MiB.

## Local development

```bash
npm install
npm run check
npm run build
npm test
npm start
```

Retrieve the token locally when adding the connector:

```bash
security find-generic-password -a jokull -s udl-mcp-token -w
```

Do not paste the token into chat. Enter it in Muse's Secure Credentials Store.
