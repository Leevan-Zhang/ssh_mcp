package mcptools

const smsInstructions = `sms: persistent SSH shells per (agent, server), addressed by alias.

START HERE: call sms_list_servers to learn which aliases you may use. An alias
absent from that list is unknown to you — do not guess names.

EXEC (sms_ssh_exec server + command):
- One foreground command per server. If a job is live, exec is refused with
  "session busy" naming the handle — poll it or sms_ssh_interrupt it. NEVER send
  a second command to a busy server.
- Blocks at most 50s no matter what you pass. io_timeout (default 10s) is idle
  time since the last output byte, not a total budget.
- Commands MUST be non-interactive: no editors, no bare read/cat/ssh, sudo needs
  NOPASSWD, ssh needs -o BatchMode=yes. A silent command that waits on stdin
  comes back as status=no_output — interrupt it.
- Status meanings: success (exit 0), command_failed (real exit code),
  running (still producing output — poll), no_output (likely waiting on stdin —
  interrupt), runtime_timeout (deadline hit, Ctrl+C sent — poll or interrupt),
  error (nothing started; handle is empty; do NOT poll).
- Non-terminal results carry exit=-1 in structured output; only success and
  command_failed have a real exit code.
- Truncation keeps the HEAD (first 32768 runes) with truncated=true and a hint
  line. Outputs over ~2 MiB are never fully captured — redirect to a file and
  read slices with sms_sftp_read offset/limit, or pipe through tail.
- new_session=1 means the shell was (re)built: cwd/env from any previous shell
  are gone; re-establish cd/export before doing work.
- A shell that idles 30 min is reaped; the next call transparently rebuilds it
  (declared via new_session) — do not assume state survives long gaps.
- Text only: stdout+stderr merged, control sequences stripped, binary mangled.
  Move binary data with sms_sftp_read/sms_sftp_write only.

POLL (sms_ssh_poll handle_id + wait_seconds 0-50):
- wait_seconds blocks until the job ends or the wait elapses — prefer one long
  poll over many quick ones. Terminal: success/command_failed/error.
- unknown handle_id means expired (jobs live 30 min after last update) or never
  issued — do not retry the poll; re-run the command if needed.

SFTP: 2MB per call. Read slices of big files with offset/limit (bytes).

AUDIT: every exec is logged server-side with its status and exit code.`
