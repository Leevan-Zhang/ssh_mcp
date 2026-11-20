# SSH MCP Server (SMS)

A single-binary SSH gateway for AI agents: persistent per-agent SSH sessions over MCP (Streamable HTTP), credential vault with per-server encryption, and a minimal white Web UI.

[中文文档](./README.zh-CN.md)

## Quick start (Docker)

```bash
docker compose up -d --build
open http://localhost:8080/ui   # set admin password on first run
```

Add a server in the UI (alias e.g. `prod-db`), create an agent, download `agent.json`, then point your MCP client at:

```json
{"mcpServers": {"sms": {"type": "streamable-http", "url": "http://localhost:8080/mcp",
  "headers": {"X-Agent-ID": "<uuid>", "Authorization": "Bearer <envelope>"}}}}
```

## Tools

| Tool | Purpose |
|---|---|
| `sms_ssh_exec` | Run a command in the agent's persistent shell (`server`, `command`, `io_timeout`, `runtime_timeout`) |
| `sms_ssh_poll` | Fetch output of a handed-off command by `handle_id` |
| `sms_ssh_interrupt` | Send Ctrl+C to the running command |
| `sms_ssh_close` | Close the agent's session on a server |
| `sms_sftp_read` / `sms_sftp_write` | Read/write small remote files (2MB cap) |

Commands run in a persistent PTY shell: `cd` and env persist across calls. Calls block up to 50s; longer commands return `status=running` + `handle_id` for polling. Each (agent, server) pair gets an isolated shell.

## Dev

```bash
go run . --addr 127.0.0.1:8080
go test ./...   # store crypto tests; e2e needs a local sshd
```

## Layout

- `main.go` — wiring only
- `internal/store` — SQLite + AES-256-GCM per-server keys (HKDF) + RSA envelopes + JSON backup
- `internal/sshmux` — connection pool, persistent shells, SFTP, timeouts
- `internal/mcptools` — MCP tools on `/mcp`
- `internal/web` — UI + REST on `/ui`, `/api/v1/...`

## License

MIT
