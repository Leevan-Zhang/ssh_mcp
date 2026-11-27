# sms ↔ Agent 契约（规范，v0.2.0）

一句话：**服务端不静默误导；每个意外状态都有明确的 status，每个 status 对应唯一的客户端动作。**

## 1. 责任边界

- **服务端**负责：shell 生命周期、输出捕获、截断声明、状态准确、鉴权。服务端不允许
  把没做成的事报成成功，不允许丢输出还不吭声，不允许把两个命令混进同一个 shell。
- **客户端（agent）**负责：只发非交互命令、把 handle 轮询到终态、不在忙的 server 上
  发第二条命令、新 shell 建好后重新确认状态。
- 双方都不猜：服务端做不到就用 `status` 明说；客户端不确定就 poll 或 list，
  不盲目重试。

## 2. 状态机

`sms_ssh_exec` / `sms_ssh_poll` 只返回以下之一：

| status | 含义 | exit_code | handle | 客户端必须 |
|---|---|---|---|---|
| `success` | 执行完，退出 0 | 0 | 有（可 poll，结果不变） | 用 output；看 `truncated` |
| `command_failed` | 执行完，退出 ≠ 0 | 真实码 | 有 | 按退出码处理 |
| `running` | 还在跑，有输出 | -1 | 有 | 带 `wait_seconds` 继续 poll；**不要**在该 server 上再 exec |
| `no_output` | 空闲满 `io_timeout` 且零字节；很可能在等 stdin | -1 | 有 | 先 `sms_ssh_interrupt` 再 poll；卡死就 `sms_ssh_close`（会杀掉 shell） |
| `runtime_timeout` | 触发 `runtime_timeout`，已发 Ctrl+C，仍在跟踪 | -1 | 有 | poll 或 interrupt |
| `error` | 压根没启动/没跟踪 | -1 | 空 | 看消息；**不要**去 poll |

终态：`success`、`command_failed`、`error`。中间态（可 poll）：`running`、`no_output`、
`runtime_timeout`。job 记录在最后更新后保留 30 分钟，之后 poll 会得到
`unknown handle_id (expired or never issued)`——重新跑命令，而不是重试。

## 3. 服务端强制规则

1. **每 server 一次只跑一条前台命令。** 有存活 job 时 `sms_ssh_exec` 直接拒绝：
   `session busy: handle <hid> still running; poll it or sms_ssh_interrupt first`。
   新命令绝不会被写进正在跑的命令的 stdin。
2. **截断保留头部。** `output` 放前 32768 个 rune，`truncated: true` 并附提示行。
   超过约 2 MiB 的输出不会被完整捕获——请重定向到文件再读。
3. **新 shell 会声明。** 新建或重建的 shell 返回 `new_session=1`、`session=<id>`、
   `cwd=<dir>` 与 `[new shell …]` 提示行。被回收的 shell 里做过的 `cd`/`export`
   已经丢失——客户端重新建立。
4. **忙就是忙。** 后台跟踪的命令会占用它的 server，直到结束、被中断或 shell
   被关闭。`sms_ssh_close` 是逃生舱。
5. **错误不带 handle。** `status=error` 的 handle 永远为空，poll 它没有意义。
   `unknown server "x"`（打错字/未配置）与 `no access to server "x"`（没授权）
   是两种错误——用 `sms_list_servers` 看自己能用什么。
6. **纯文本输出。** stdout+stderr 合并；ANSI/控制序列被剥掉；二进制内容会被
   破坏而非保留——二进制请走 `sms_sftp_read` 传。

## 4. 客户端必须遵守的上限

- 每次调用最多阻塞 50 秒，`runtime_timeout` 传再大也没用。
- `io_timeout`（默认 10 秒）是**距最后一个字节的空闲时间**，不是总时长。
- 命令必须是**非交互**的：`sudo` 需 NOPASSWD，`ssh` 加 `-o BatchMode=yes`，
  不开编辑器，不用裸 `read`/`cat`/`ssh`。
- `sms_sftp_read` 单次上限 2 MiB；分段读请用 `offset`/`limit`。
