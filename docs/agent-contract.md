# sms ↔ Agent contract (normative, v0.2.0)

One sentence: **the server never silently misleads; every unexpected state has an explicit
status, and every status has exactly one correct client action.**

## 1. Responsibility boundary

- **Server** owns: shell lifecycle, output capture, truncation marking, status accuracy,
  authorization checks. The server MUST NOT report success for something it did not do,
  MUST NOT drop output without saying so, and MUST NOT mix two commands into one shell.
- **Client (agent)** owns: choosing non-interactive commands, polling handles to completion,
  never issuing a second command on a busy server, and re-reading state after a new shell.
- Neither side guesses: if the server cannot do what was asked, it says so in `status`;
  if the client is unsure, it polls or lists — it does not retry blindly.

## 2. Status machine

`sms_ssh_exec` / `sms_ssh_poll` return exactly one of:

| status | meaning | exit_code | handle | client MUST |
|---|---|---|---|---|
| `success` | finished, exit 0 | 0 | set (pollable, returns same result) | use output; check `truncated` |
| `command_failed` | finished, exit ≠ 0 | actual code | set | handle per exit code |
| `running` | still running, producing output | -1 | set | `sms_ssh_poll` with `wait_seconds`; do NOT exec again on this server |
| `no_output` | idle `io_timeout` with zero bytes; likely waiting on stdin | -1 | set | `sms_ssh_interrupt`, then poll; if stuck, `sms_ssh_close` (kills shell) |
| `runtime_timeout` | `runtime_timeout` hit, Ctrl+C sent, still tracked | -1 | set | poll or interrupt |
| `error` | nothing started/tracked | -1 | empty | read the message; do NOT poll |

Terminal: `success`, `command_failed`, `error`. Interim (pollable): `running`, `no_output`,
`runtime_timeout`. A job record lives 30 min after its last update; afterwards
`sms_ssh_poll` answers `unknown handle_id (expired or never issued)` — re-run, don't retry.

## 3. Hard rules the server enforces

1. **One foreground command per server.** While a job is live on a server, `sms_ssh_exec`
   is refused with `session busy: handle <hid> still running; poll it or sms_ssh_interrupt first`.
   The new command is never written into the running command's stdin.
2. **Truncation keeps the head.** `output` holds the first 32768 runes; `truncated: true`
   plus a hint line. Outputs over ~2 MiB are not fully captured — redirect to a file.
3. **New shells are declared.** A fresh or rebuilt shell returns `new_session=1`,
   `session=<id>`, `cwd=<dir>` and a `[new shell …]` notice. `cd`/`export` from a
   reaped shell are gone — the client re-establishes them.
4. **Busy means busy.** A background-tracked command holds its server until it ends,
   is interrupted, or the shell is closed. `sms_ssh_close` is the escape hatch.
5. **Errors carry no handle.** `status=error` always has an empty handle; polling it is
   meaningless. `unknown server "x"` (typo / not configured) and `no access to server "x"`
   (not granted) are different errors — use `sms_list_servers` to see what's available.
6. **Text-only output.** stdout+stderr merged; ANSI/control sequences stripped; binary is
   mangled, not preserved — transfer binary via `sms_sftp_read`.

## 4. Limits the client must respect

- Every call blocks at most 50 s, regardless of `runtime_timeout`.
- `io_timeout` (default 10 s) is idle time since the last byte, not a total budget.
- Commands MUST be non-interactive: `sudo` needs NOPASSWD, `ssh` needs `-o BatchMode=yes`,
  no editors, no bare `read`/`cat`/`ssh`.
- `sms_sftp_read` cap 2 MiB per call; use `offset`/`limit` for slices.
