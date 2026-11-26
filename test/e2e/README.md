# e2e 隔离测试

每次跑起独立 bridge 网络、独立命名卷、sms 容器、sshd 容器、curl 客户端容器，
零宿主机端口映射，并发多轮不串数据。跑完默认删除容器、网络、卷，
结果落盘在宿主机 `test-results/e2e-{MMDDHHMM}-basic/`，永不自动删除。

## 前置

- docker 可用，已构建 `sms-test-sshd:local`（`testdata/sshd/Dockerfile`）
- sms 镜像由 `scripts/deploy.sh` 构建，形如 `ssh_mcp_{version-date}`

## 一条命令

```bash
cd test/e2e
E2E_SMS_IMAGE=ssh_mcp_v0.1.0-mvp-dirty-11250026 go test -run TestE2EBasic -count=1 -v
```

保留现场排查：`E2E_KEEP=1` 会保留容器、网络、卷，并打印进入命令。

## 结果目录

- `e2e.log` 编排与用例级步骤
- `sms.log` / `sshd.log` 双容器全量日志
- `mcp-*.json` 每次 MCP 调用的请求响应明文
- `agent-page.html` / `backup.json` / `curl-debug.txt` 关键 dump
- `mcp-init-hdr.txt` / `mcp-init-resp.txt` 握手凭证

## debug 开关

- sms 侧默认注入 `SMS_DEBUG=1` `SMS_LOG_LEVEL=debug`（见 `internal/netx.Setup`）
- sshd 侧 `sshd -D -e` 前台输出认证日志
- 测试侧 `go test -v` 输出全量 HTTP/CURL 与 JSON-RPC 明文

## 用例覆盖

冒烟（healthz/setup/login）→ UI 建 server/agent/授权 → MCP exec/多行/poll 接力/
interrupt/close → SFTP 读写 → 备份导出短口令 400 与正常导出。
