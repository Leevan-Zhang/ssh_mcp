# SSH MCP 服务器（SMS）

给 AI Agent 用的单二进制 SSH 网关：基于 MCP（Streamable HTTP）的常驻会话、按服务器独立加密的凭据库、纯白极简 Web 管理界面。

[English](./README.md)

## 快速开始（Docker）

```bash
docker compose up -d --build
open http://localhost:8080/ui   # 首次打开先设管理员密码
```

在页面里加一台服务器（别名如 `prod-db`），建一个 Agent 并下载 `agent.json`，然后 MCP 客户端这样配：

```json
{"mcpServers": {"sms": {"type": "streamable-http", "url": "http://localhost:8080/mcp",
  "headers": {"X-Agent-ID": "<uuid>", "Authorization": "Bearer <envelope>"}}}}
```

## 工具

| 工具 | 用途 |
|---|---|
| `sms_ssh_exec` | 在该 Agent 的常驻 shell 里执行命令（参数 `server`、`command`、`io_timeout`、`runtime_timeout`） |
| `sms_ssh_poll` | 按 `handle_id` 取回长命令的输出 |
| `sms_ssh_interrupt` | 发 Ctrl+C 中断正在跑的命令 |
| `sms_ssh_close` | 关闭该 Agent 在某服务器上的会话 |
| `sms_sftp_read` / `sms_sftp_write` | 读写远端小文件（2MB 上限） |

命令跑在常驻 PTY shell 里，`cd` 与环境变量跨调用保持。单次调用最多等 50 秒，超长命令返回 `status=running` + `handle_id` 轮询。每个（Agent，服务器）二元组一条隔离会话，互不可见。

## 本地开发

```bash
go run . --addr 127.0.0.1:8080
go test ./...
```

## 目录

- `main.go` —— 只做装配
- `internal/store` —— SQLite＋每服独立 AES-256-GCM 密钥（HKDF 派生）＋RSA 信封＋JSON 备份
- `internal/sshmux` —— 连接池、常驻 shell、SFTP、超时引擎
- `internal/mcptools` —— `/mcp` 上的 MCP 工具
- `internal/web` —— `/ui` 界面与 `/api/v1/...` 接口

## 许可证

MIT
