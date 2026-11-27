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
| `sms_ssh_exec` | Run a command in the agent's persistent shell (`server`, `command`, `io_timeout`, `runtime_timeout`). Non-interactive only; one foreground command per server |
| `sms_list_servers` | List aliases this agent may use, with exec/sftp permissions |
| `sms_ssh_poll` | Check a handed-off command by `handle_id` (`wait_seconds` 0-50 blocks) |
| `sms_ssh_interrupt` | Send Ctrl+C to the running command (optional `handle_id`) |
| `sms_ssh_close` | Close the agent's session on a server (aborts its live job) |
| `sms_sftp_read` / `sms_sftp_write` | Read/write remote files (2MB cap per call; read supports `offset`/`limit` slices) |

Commands run in a persistent PTY shell: `cd` and env persist across calls within one shell, but an idled-out (30 min) or rebuilt shell is declared with `new_session=1` — re-establish state. Calls block up to 50s; longer commands return interim `status` (`running`/`no_output`/`runtime_timeout`) + `handle_id` for polling. While a job is live, exec on the same server is refused (`session busy`); output keeps the head with `truncated=true` when cut. Error contract: [`docs/agent-contract.md`](./docs/agent-contract.md). Each (agent, server) pair gets an isolated shell.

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
