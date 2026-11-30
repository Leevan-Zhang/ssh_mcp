# Agent 测试指南

> 给在本仓库工作的 AI agent / 开发者：改完代码后按什么顺序测、每层跑什么、什么时候必须上 e2e、跑完怎么清理 docker 现场。测试结构变化时同步更新本文件。

## 总原则

任何改动都按三层从便宜到贵依次跑，前一层不过不进下一层：第一层静态检查（gofmt、go vet），第二层单元测试（`go test ./...`），第三层 e2e（需要 docker，只在动了 MCP 主链路、持久化、部署或发布前跑）。

判断标准一句话：单测管逻辑，e2e 管整条链路（UI 建 server/agent → 授权 → MCP 工具 → SFTP → 备份）。凡是改的行为会体现在 `docs/agent-contract.md` 的状态机或错误信息里，就必须跑 e2e。

## 改动范围 → 要跑什么

| 改动范围 | 必跑 | 视情况加跑 |
|---|---|---|
| 任意 Go 代码 | `gofmt -l .`、`go vet ./...`、`go test ./...`、`go build ./...` | — |
| `internal/store`（加密/凭据/备份） | 包含在 `go test ./...` | 改了备份格式 → e2e 的备份导出段 |
| `internal/sshmux`（shell/超时/截断） | 包含在 `go test ./...` | 改了 PTY 输出解析、超时引擎、退出码 → e2e |
| `internal/mcptools`（MCP 工具/鉴权） | 包含在 `go test ./...` | 改了工具行为或错误契约 → e2e |
| `internal/web`（UI/REST） | 包含在 `go test ./...` | 改了 agent 创建/授权/备份导出流程 → e2e |
| `main.go` / `Dockerfile` / 部署脚本 | `docker build .` | e2e |
| `docs/agent-contract.md`（错误契约） | 同步核对 `internal/mcptools` 断言 | e2e |
| 发布 / 合入 main 前 | 全部三层 | — |

## 第一层：静态检查（每次必跑）

```bash
gofmt -l .          # 输出为空才算过
go vet ./...
```

## 第二层：单元测试（每次必跑）

```bash
go test ./...       # 在仓库根目录跑；test/e2e 是独立 module，不会被这条命令执行
go build ./...
```

只测单个包时：`go test ./internal/store/... -count=1` 这样按包跑。

单测分布与各自管什么：

| 位置 | 覆盖内容 |
|---|---|
| `internal/store/store_test.go` | 服务器凭据加解密、master key 环境变量、agent 鉴权与 RSA 信封、活动时间戳、schema 迁移幂等、授权关系、备份导出导入 |
| `internal/sshmux/mux_parse_test.go` | 退出码 marker 解析、OSC/控制序列清理、cwd 提取、截断保头部、base64 往返 |
| `internal/sshmux/mux_wrap_test.go` | 命令封装：状态持久化、退出码、流式输出 |
| `internal/sshmux/mux_pump_test.go` | 读超时下缓冲帧送达、job TTL 续期、shell 退出时退出码上报 |
| `internal/mcptools/tools_test.go` | MCP 鉴权中间件：坏信封拒绝、last_seen / last_action 记录 |
| `internal/web/web_auth_test.go` | setup fail-closed、登录限速、CSRF 拒绝、server 增删改（密钥保留/替换/重名拒绝）、会话过期与登出、Cookie 安全标志、备份导出口令校验 |
| `internal/web/web_agents_test.go` | agent 创建后凭据只显示一次、信封下载与过期、列表连接状态（在线 / 过期离线 / 从未见过 / 禁用） |

## 第三层：e2e（`test/e2e`，需要 docker）

唯一用例 `TestE2EBasic`，跑通整条链路：healthz → 初始化管理员 → UI 建 server（`e2e-sshd` → `sshd:22`，root/testpass）→ 建 agent 拿信封 → 授权 exec+sftp → MCP exec（单条 / 多行）→ SFTP 写读回环 → poll 未知 handle 必须报错 → 长命令 `io_timeout=1` 转 handle 轮询接力 → interrupt → close → 备份导出短口令 400 → 正常导出。

每轮编排（`test/e2e/internal/netx`）起独立资源：网络 `sms-e2e-net-{stamp}`、卷 `sms-e2e-data-{stamp}`、容器 `sms-e2e-{stamp}-sms/-sshd/-client`，全部无宿主机端口映射，可并发多轮不串数据。

### 前置

```bash
docker build -t sms-test-sshd:local testdata/sshd   # 已建过可跳过，本机一般常驻
./scripts/deploy.sh                                  # 构建业务镜像，记下打印的镜像名 ssh_mcp_xxx
```

### 跑

```bash
cd test/e2e
E2E_SMS_IMAGE=ssh_mcp_xxx go test -run TestE2EBasic -count=1 -v
```

注意两点：

- 没设 `E2E_SMS_IMAGE` 时整条用例直接 skip 且不报错——别把 skip 当通过。
- `helpers_test.go` 写死了 `os.Setenv("E2E_KEEP", "1")`，等于默认保留现场，跑完必须手动清理（见下节）。真要留现场调试再用 `E2E_KEEP=1` 显式控制。

### 产物

结果目录在仓库根 `test-results/e2e-{MMDDHHMM}-basic/`（`e2e.log`、`sms.log`、`sshd.log`、`mcp-*.json`、`backup.json` 等），永不自动删除，只增不减，占空间了手动清旧目录。

已知坑：`e2e_test.go` 里结果目录写死了宿主机绝对路径 `/Users/leevan/Documents/cmdc_workplace/ssh_mcp/`，换机器或换路径要改这一行。

### 跑完必做：清理 docker 现场

因为 `E2E_KEEP=1` 被写死，e2e 不会自己删容器；`scripts/deploy.sh` 起的部署容器也常驻。每轮收尾执行：

```bash
# e2e 遗留
docker rm -f $(docker ps -aq --filter "name=sms-e2e-") 2>/dev/null || true
docker network ls --format '{{.Name}}' | grep '^sms-e2e-net-'   | xargs -r docker network rm
docker volume ls --format '{{.Name}}'  | grep '^sms-e2e-data-'  | xargs -r docker volume rm

# deploy.sh 遗留
docker rm -f $(docker ps -aq --filter "name=ssh_mcp_") 2>/dev/null || true
docker network ls --format '{{.Name}}' | grep '^sms-deploy-'      | xargs -r docker network rm
docker volume ls --format '{{.Name}}'  | grep '^sms-deploy-data-' | xargs -r docker volume rm

# 旧业务镜像（保留 sms-test-sshd:local，下轮复用）
docker images --format '{{.Repository}}' | grep '^ssh_mcp_' | xargs -r docker rmi
```

## CI 对照（`.github/workflows/ci.yml`）

push / PR 自动跑：`gofmt -l .`、`go vet ./...`、`go test ./...`、linux amd64/arm64 交叉编译、`docker build`。e2e job 只在手动 `workflow_dispatch` 时触发——所以 e2e 必须本地自己跑，CI 不会替你兜底。

## 相关文档

- `test/e2e/README.md` — e2e 编排细节与 debug 开关
- `docs/agent-contract.md` / `docs/agent-contract.zh-CN.md` — 工具状态机与错误契约，e2e 断言的依据
- `README.md` / `README.zh-CN.md` — 快速开始
