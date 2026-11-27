package sshmux

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Leevan-Zhang/ssh_mcp/internal/store"
	"github.com/google/uuid"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

const (
	DefaultIOTimeout = 10 * time.Second
	MaxWaitPerCall   = 50 * time.Second
	MaxOutputBytes   = 2 << 20
	MaxInlineRunes   = 32 << 10
	MaxSFTPBytes     = 2 << 20
	idleReapAfter    = 30 * time.Minute
)

const (
	StatusSuccess        = "success"
	StatusCommandFailed  = "command_failed"
	StatusRunning        = "running"
	StatusNoOutput       = "no_output"
	StatusRuntimeTimeout = "runtime_timeout"
	StatusError          = "error"
)

const InterimExitCode = -1

// isTerminalStatus reports whether st ends a command: after it the client must
// not poll again.
func isTerminalStatus(st string) bool {
	return st == StatusSuccess || st == StatusCommandFailed || st == StatusError
}

const truncHintFmt = "\n[output truncated: kept first %d of %d runes; redirect to a file and read with tail -n, or use sms_sftp_read with offset/limit]"

type ExecResult struct {
	Status     string `json:"status"`
	ExitCode   int    `json:"exit_code"`
	Output     string `json:"output"`
	Stderr     string `json:"stderr"`
	Truncated  bool   `json:"truncated"`
	HandleID   string `json:"handle_id"`
	Cwd        string `json:"cwd,omitempty"`
	SessionID  string `json:"session_id,omitempty"`
	NewSession bool   `json:"new_session,omitempty"`
}

type job struct {
	id         string
	agentID    string
	alias      string
	command    string
	updatedAt  time.Time
	terminal   bool
	done       chan struct{}
	result     ExecResult
	sessionID  string
	newSession bool
	err        error
}

type session struct {
	key       string
	sessionID string
	client    *ssh.Client
	sess      *ssh.Session
	stdin     io.WriteCloser
	stdout    io.Reader
	mu        sync.Mutex
	lastUse   time.Time
	closed    atomic.Bool
	closeOnce sync.Once
	busy      atomic.Bool
	// frames carries stdout chunks from the single pump goroutine.
	frames chan []byte
	// pumpErr holds the pump's terminal error, if any.
	pumpErr chan error
	// readMu enforces a single reader on frames: either a foreground Exec or the
	// background poll that took over from it. Without this, a leftover background
	// poll competes with the next Exec and swallows that command's output.
	readMu sync.Mutex
	// bgMu guards bgActive/bgStop, which let Exec ask a background poll to hand
	// the read stream over before it starts its own command.
	bgMu     sync.Mutex
	bgActive bool
	bgStop   chan struct{}
}

type Mux struct {
	st       *store.Store
	mu       sync.Mutex
	jobsMu   sync.Mutex
	sessions map[string]*session
	creating map[string]chan *session
	creatErr map[string]error
	jobs     map[string]*job
	stopCh   chan struct{}
}

const jobTTL = 30 * time.Minute

func New(st *store.Store) *Mux {
	m := &Mux{st: st, sessions: map[string]*session{}, creating: map[string]chan *session{}, creatErr: map[string]error{}, jobs: map[string]*job{}, stopCh: make(chan struct{})}
	go m.reaper()
	go m.jobReaper()
	return m
}

func (m *Mux) Close() {
	close(m.stopCh)
	m.mu.Lock()
	sessions := make([]*session, 0, len(m.sessions))
	for _, s := range m.sessions {
		sessions = append(sessions, s)
	}
	m.mu.Unlock()
	for _, s := range sessions {
		s.close()
	}
}

func (m *Mux) reaper() {
	t := time.NewTicker(5 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-m.stopCh:
			return
		case <-t.C:
			var stale []*session
			m.mu.Lock()
			for k, s := range m.sessions {
				s.mu.Lock()
				idle := time.Since(s.lastUse)
				s.mu.Unlock()
				if idle > idleReapAfter && !s.busy.Load() {
					stale = append(stale, s)
					delete(m.sessions, k)
				}
			}
			m.mu.Unlock()
			for _, s := range stale {
				s.close()
			}
		}
	}
}

func (m *Mux) jobReaper() {
	t := time.NewTicker(5 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-m.stopCh:
			return
		case <-t.C:
			now := time.Now()
			m.jobsMu.Lock()
			for hid, j := range m.jobs {
				if now.Sub(j.updatedAt) > jobTTL {
					delete(m.jobs, hid)
				}
			}
			m.jobsMu.Unlock()
		}
	}
}

func (s *session) close() {
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		if s.stdin != nil {
			s.stdin.Close()
		}
		if s.sess != nil {
			s.sess.Close()
		}
		if s.client != nil {
			s.client.Close()
		}
	})
}

func (s *session) isClosed() bool { return s.closed.Load() }

// beginBackground marks a background poll as the read-stream owner. The caller
// must still hold readMu so the poll cannot start reading before the foreground
// Exec releases it.
func (s *session) beginBackground() chan struct{} {
	stop := make(chan struct{})
	s.bgMu.Lock()
	s.bgActive = true
	s.bgStop = stop
	s.bgMu.Unlock()
	return stop
}

// endBackground clears the background reader registration.
func (s *session) endBackground() {
	s.bgMu.Lock()
	s.bgActive = false
	s.bgStop = nil
	s.bgMu.Unlock()
}

// stopBackground asks a running background poll to give up the read stream. It
// returns only once the poll no longer holds readMu, so the caller can safely
// become the sole reader.
func (s *session) stopBackground() {
	s.bgMu.Lock()
	stop := s.bgStop
	active := s.bgActive
	s.bgMu.Unlock()
	if !active || stop == nil {
		return
	}
	select {
	case <-stop:
	default:
		close(stop)
	}
	// Wait for the poll goroutine to release the reader. Closing the session
	// unblocks a poll stuck in readWithTimeout, but here a short poll interval
	// guarantees it notices the stop channel.
	s.readMu.Lock()
	s.readMu.Unlock()
}

func (m *Mux) dialConfig(sv *store.ServerWithSecret) (*ssh.ClientConfig, error) {
	var method ssh.AuthMethod
	switch sv.AuthType {
	case "key":
		key, err := ssh.ParsePrivateKey([]byte(sv.Secret))
		if err != nil {
			if strings.Contains(err.Error(), "encrypted") || strings.Contains(err.Error(), "passphrase") {
				return nil, fmt.Errorf("encrypted private keys not supported in MVP, use unencrypted key")
			}
			return nil, fmt.Errorf("bad private key: %v", err)
		}
		method = ssh.PublicKeys(key)
	default:
		method = ssh.Password(sv.Secret)
	}
	return &ssh.ClientConfig{
		User:            sv.Username,
		Auth:            []ssh.AuthMethod{method},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         10 * time.Second,
	}, nil
}

func (m *Mux) getSession(agentID, alias string) (*session, bool, error) {
	key := agentID + "\x00" + alias
	m.mu.Lock()
	if s, ok := m.sessions[key]; ok {
		if !s.isClosed() {
			s.mu.Lock()
			s.lastUse = time.Now()
			s.mu.Unlock()
			m.mu.Unlock()
			return s, false, nil
		}
		delete(m.sessions, key)
	}
	if ch, ok := m.creating[key]; ok {
		m.mu.Unlock()
		s := <-ch
		if s == nil {
			m.mu.Lock()
			err := m.creatErr[key]
			m.mu.Unlock()
			if err != nil {
				return nil, false, err
			}
			return nil, false, fmt.Errorf("session creation failed")
		}
		return s, true, nil
	}
	ch := make(chan *session, 1)
	m.creating[key] = ch
	m.mu.Unlock()

	s, err := m.buildSession(key, alias)
	m.mu.Lock()
	if err != nil {
		m.creatErr[key] = err
		close(ch)
		delete(m.creating, key)
		m.mu.Unlock()
		return nil, false, err
	}
	m.sessions[key] = s
	delete(m.creating, key)
	delete(m.creatErr, key)
	ch <- s
	m.mu.Unlock()
	return s, true, nil
}

func (m *Mux) buildSession(key, alias string) (*session, error) {
	sv, err := m.st.GetServer(alias)
	if err != nil {
		return nil, fmt.Errorf("unknown server %q", alias)
	}
	cfg, err := m.dialConfig(sv)
	if err != nil {
		return nil, err
	}
	addr := fmt.Sprintf("%s:%d", sv.Host, sv.Port)
	client, err := ssh.Dial("tcp", addr, cfg)
	if err != nil {
		return nil, fmt.Errorf("ssh dial %s: %v", addr, err)
	}
	// Prime a minimal rc so interactive shells start clean: safe to run even
	// when the server shell isn't sh-compatible (errors ignored).
	if es, err := client.NewSession(); err == nil {
		_, _ = es.CombinedOutput("printf 'export TERM=dumb\\nPS1=\"$ \"\\nPROMPT=\"$ \"\\nRPROMPT=\"\"\\nprecmd(){ :; }\\npreexec(){ :; }\\nunsetopt ZLE 2>/dev/null\\nset +o vi 2>/dev/null; set +o emacs 2>/dev/null\\nstty -echo -echoctl 2>/dev/null\\n' > ~/.sms-rc 2>/dev/null; echo ok")
		es.Close()
	}
	ch, err := client.NewSession()
	if err != nil {
		client.Close()
		return nil, err
	}
	modes := ssh.TerminalModes{ssh.ECHO: 0, ssh.TTY_OP_ISPEED: 14400, ssh.TTY_OP_OSPEED: 14400}
	if err := ch.RequestPty("dumb", 24, 200, modes); err != nil {
		ch.Close()
		client.Close()
		return nil, err
	}
	stdin, err := ch.StdinPipe()
	if err != nil {
		ch.Close()
		client.Close()
		return nil, err
	}
	stdout, err := ch.StdoutPipe()
	if err != nil {
		ch.Close()
		client.Close()
		return nil, err
	}
	if err := ch.Shell(); err != nil {
		ch.Close()
		client.Close()
		return nil, err
	}
	s := &session{key: key, sessionID: uuid.NewString(), client: client, sess: ch, stdin: stdin, stdout: stdout, lastUse: time.Now()}
	s.startPump()
	// Drain the login banner + first prompt, then silence the shell via a
	// separate exec channel (no PTY echo there) plus a READY marker on the shell.
	time.Sleep(800 * time.Millisecond)
	if es, err := client.NewSession(); err == nil {
		if out, err := es.CombinedOutput("printf 'export TERM=dumb\\nPS1=\"$ \"\\nPROMPT=\"$ \"\\nRPROMPT=\"\"\\nprecmd(){ :; }\\npreexec(){ :; }\\nunset RPROMPT RPS1 2>/dev/null\\n' >> ~/.hushlogin 2>/dev/null; touch ~/.hushlogin; echo done"); err == nil {
			_ = out
		}
		es.Close()
	}
	// Echo stays ON at the PTY layer (termios ECHO is per-request and the
	// server may ignore ECHO:0); instead strip the echoed input line from
	// output by matching command text in Exec.
	s.mu.Lock()
	_, _ = io.WriteString(stdin, "export TERM=dumb HISTFILE=/dev/null; PS1='$ '; PROMPT='$ '; RPROMPT=''; precmd(){ :; } 2>/dev/null; preexec(){ :; } 2>/dev/null; printf '\\n__SMS_READY__\\n'\n")
	s.mu.Unlock()
	readyBuf := make([]byte, 32768)
	readyDeadline := time.Now().Add(10 * time.Second)
	ready := false
	for !ready && time.Now().Before(readyDeadline) {
		_ = stdout
		n, err := readWithTimeout(s, 500*time.Millisecond, readyBuf)
		if n > 0 && strings.Contains(string(readyBuf[:n]), "__SMS_READY__") {
			ready = true
		}
		if err != nil {
			break
		}
	}
	return s, nil
}

// lookupSession returns the published session for key without creating one.
func (m *Mux) lookupSession(agentID, alias string) (*session, bool) {
	key := agentID + "\x00" + alias
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[key]
	if !ok || s.isClosed() {
		return nil, false
	}
	return s, true
}

func (s *session) startPump() {
	s.frames = make(chan []byte, 256)
	s.pumpErr = make(chan error, 1)
	go func() {
		buf := make([]byte, 32768)
		for {
			n, err := s.stdout.Read(buf)
			if n > 0 {
				cp := append([]byte(nil), buf[:n]...)
				s.frames <- cp
			}
			if err != nil {
				s.pumpErr <- err
				close(s.frames)
				return
			}
		}
	}()
}

func readWithTimeout(s *session, d time.Duration, buf []byte) (int, error) {
	// Frames buffered before the pump died must be delivered before its error.
	// The pump publishes pumpErr and then closes frames, so a plain select could
	// pick the error while output is still queued, dropping it.
	if n, ok := drainFrame(s, buf); ok {
		return n, nil
	}
	select {
	case chunk, ok := <-s.frames:
		if !ok {
			return 0, s.terminalErr()
		}
		return copy(buf, chunk), nil
	case err := <-s.pumpErr:
		if n, ok := drainFrame(s, buf); ok {
			return n, nil
		}
		return 0, err
	case <-time.After(d):
		return 0, fmt.Errorf("timeout")
	}
}

func drainFrame(s *session, buf []byte) (int, bool) {
	select {
	case chunk, ok := <-s.frames:
		if !ok {
			return 0, false
		}
		return copy(buf, chunk), true
	default:
		return 0, false
	}
}

func (s *session) terminalErr() error {
	select {
	case err := <-s.pumpErr:
		return err
	default:
		return io.EOF
	}
}

// finishResult shapes a raw ExecResult body into its wire form: head-kept
// truncation with Truncated=true plus a hint line, and the new-shell notice
// when the shell was (re)built for this command. The trailing __SMS_CWD__
// marker is stripped from display output after Cwd is extracted.
func finishResult(res ExecResult, rawBody string, newShell bool) ExecResult {
	if cwd := shellCwd(rawBody); cwd != "" {
		res.Cwd = cwd
	}
	rawBody = stripCwdMarker(rawBody)
	text, trunc := truncInline(rawBody)
	out := text
	if trunc {
		out += fmt.Sprintf(truncHintFmt, MaxInlineRunes, truncTotal(rawBody))
	}
	if newShell {
		out = "[new shell: cd/env from any previous shell is gone; re-establish it]\n" + out
	}
	res.Output = out
	res.Truncated = trunc
	return res
}

// stripCwdMarker removes the trailing wrapper-appended cwd marker line so the
// client sees only its own command output. The directory is still reported
// via ExecResult.Cwd.
func stripCwdMarker(body string) string {
	const mark = "__SMS_CWD__"
	lines := strings.Split(body, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		t := strings.TrimSpace(lines[i])
		if t == "" {
			continue
		}
		if strings.HasPrefix(t, mark) {
			lines = append(lines[:i], lines[i+1:]...)
		}
		break
	}
	return strings.Join(lines, "\n")
}

// shellCwd extracts the trailing __SMS_CWD__ marker the wrapper appends.
// Absence (old shells, marker eaten by a weird prompt) means "unknown", not "".
func shellCwd(body string) string {
	const mark = "__SMS_CWD__"
	idx := strings.LastIndex(body, mark)
	if idx < 0 {
		return ""
	}
	rest := strings.TrimSpace(body[idx+len(mark):])
	if i := strings.IndexAny(rest, "\r\n"); i >= 0 {
		rest = rest[:i]
	}
	return strings.TrimSpace(rest)
}

// interimResult builds a non-terminal result: no valid exit code yet, output
// marked interim so the client knows it must poll.
func interimResult(status, rawBody string, newShell bool) ExecResult {
	return finishResult(ExecResult{Status: status, ExitCode: InterimExitCode}, rawBody, newShell)
}

// finalResult builds a terminal result with the real exit code.
func finalResult(body string, code int, newShell bool) ExecResult {
	res := ExecResult{Status: StatusSuccess, ExitCode: code}
	if code != 0 {
		res.Status = StatusCommandFailed
	}
	return finishResult(res, body, newShell)
}

func (m *Mux) Exec(agentID, alias, command string, ioTimeout, runtimeTimeout time.Duration) ExecResult {
	if ioTimeout <= 0 {
		ioTimeout = DefaultIOTimeout
	}
	hid := uuid.NewString()
	endMarker := "SMSEND" + hid
	wrapped := buildWrapped(endMarker, command)

	var s *session
	var werr error
	var newShell bool
	for attempt := 0; ; attempt++ {
		var serr error
		var fresh bool
		s, fresh, serr = m.getSession(agentID, alias)
		if serr != nil {
			return ExecResult{Status: StatusError, ExitCode: InterimExitCode, Output: serr.Error()}
		}
		if live := m.liveJobFor(agentID, alias); live != "" {
			return ExecResult{Status: StatusError, ExitCode: InterimExitCode, Output: fmt.Sprintf("session busy: handle %s still running on %q; poll it or call sms_ssh_interrupt first", live, alias)}
		}
		if attempt == 0 {
			newShell = fresh || s.sessionID == ""
		}
		if s.sessionID == "" {
			s.sessionID = uuid.NewString()
		}
		if !s.busy.CompareAndSwap(false, true) {
			return ExecResult{Status: StatusError, ExitCode: InterimExitCode, Output: fmt.Sprintf("session busy on %q; poll the running handle or call sms_ssh_interrupt first", alias)}
		}
		// Reclaim the read stream from any background poll before draining, so a
		// leftover poll cannot consume this command's output. No live job exists
		// at this point, so nothing is silently abandoned.
		s.stopBackground()
		s.readMu.Lock()
		s.mu.Lock()
		drainBuf := make([]byte, 32768)
		for {
			n, derr := readWithTimeout(s, 100*time.Millisecond, drainBuf)
			if n <= 0 || derr != nil {
				break
			}
		}
		s.lastUse = time.Now()
		_, werr = io.WriteString(s.stdin, wrapped)
		s.mu.Unlock()
		if werr == nil {
			break
		}
		s.readMu.Unlock()
		// The shell is gone (a command may have called exit): drop it and
		// reconnect once so the caller does not see a spurious failure.
		s.busy.Store(false)
		m.dropSession(agentID, alias)
		newShell = true
		if attempt > 0 {
			return ExecResult{Status: StatusError, ExitCode: InterimExitCode, Output: werr.Error()}
		}
	}
	defer s.readMu.Unlock()
	defer s.busy.Store(false)

	deadline := time.Now().Add(MaxWaitPerCall)
	var hardDeadline time.Time
	if runtimeTimeout > 0 {
		hardDeadline = time.Now().Add(runtimeTimeout)
	}
	var out bytes.Buffer
	buf := make([]byte, 32768)
	lastData := time.Now()

	annotate := func(res ExecResult) ExecResult {
		res.HandleID = hid
		res.SessionID = s.sessionID
		res.NewSession = newShell
		return res
	}
	promote := func(status string) ExecResult {
		res := annotate(interimResult(status, finalizeOutput(out.String(), endMarker), newShell))
		m.storeJobEx(hid, agentID, alias, command, res, s.sessionID, newShell)
		m.claimJob(hid)
		go m.pollBackground(s, s.beginBackground(), agentID, alias, hid, endMarker, out.String())
		return res
	}

	for {
		now := time.Now()
		if !hardDeadline.IsZero() && now.After(hardDeadline) {
			m.sendBreak(s)
			return promote(StatusRuntimeTimeout)
		}
		if now.After(deadline) {
			return promote(StatusRunning)
		}
		if now.Sub(lastData) > ioTimeout {
			// Zero output for a full idle window: the command is most likely
			// waiting on stdin (cat/read/ssh/sudo prompt). Say so explicitly
			// instead of pretending it is a slow-but-working command.
			if out.Len() == 0 {
				return promote(StatusNoOutput)
			}
			return promote(StatusRunning)
		}
		remain := time.Until(deadline)
		if !hardDeadline.IsZero() {
			if h := time.Until(hardDeadline); h < remain {
				remain = h
			}
		}
		wait := minDur(remain, 500*time.Millisecond)
		n, rerr := readWithTimeout(s, wait, buf)
		if rerr != nil {
			if rerr.Error() == "timeout" {
				continue
			}
			// The shell exited (a command may have called exit). The EXIT trap
			// already emitted the end marker, so prefer a parsed frame over
			// reporting a bare transport error.
			if body, code, ok := tryParseMarker(cleanOutput(out.String()), endMarker); ok {
				res := annotate(finalResult(body, code, newShell))
				m.storeJobEx(hid, agentID, alias, command, res, s.sessionID, newShell)
				m.dropSession(agentID, alias)
				return res
			}
			m.dropSession(agentID, alias)
			return ExecResult{Status: StatusError, ExitCode: InterimExitCode, Output: "session closed"}
		}
		if n > 0 {
			lastData = time.Now()
			out.Write(buf[:n])
			if out.Len() > MaxOutputBytes+65536 {
				b := out.Bytes()
				out.Reset()
				out.Write(b[len(b)-MaxOutputBytes:])
			}
			if body, code, ok := tryParseMarker(cleanOutput(out.String()), endMarker); ok {
				res := annotate(finalResult(body, code, newShell))
				m.storeJobEx(hid, agentID, alias, command, res, s.sessionID, newShell)
				return res
			}
		}
	}
}

func (m *Mux) readSession(s *session, agentID, alias string, d time.Duration, buf []byte) (int, error) {
	m.mu.Lock()
	cur, ok := m.sessions[agentID+"\x00"+alias]
	m.mu.Unlock()
	if !ok || cur != s {
		return 0, fmt.Errorf("session replaced")
	}
	return readWithTimeout(s, d, buf)
}

func (m *Mux) pollBackground(s *session, stop chan struct{}, agentID, alias, hid, endMarker, prefix string) {
	defer s.endBackground()
	s.readMu.Lock()
	defer s.readMu.Unlock()

	mkInterim := func(status, raw string) ExecResult {
		res := interimResult(status, finalizeOutput(raw, endMarker), false)
		res.HandleID = hid
		if j, ok := m.jobs[hid]; ok {
			res.SessionID = j.sessionID
			res.NewSession = j.newSession
		}
		return res
	}
	mkFinal := func(body string, code int) ExecResult {
		res := finalResult(body, code, false)
		res.HandleID = hid
		if j, ok := m.jobs[hid]; ok {
			res.SessionID = j.sessionID
			res.NewSession = j.newSession
		}
		return res
	}

	var out bytes.Buffer
	out.WriteString(prefix)
	timer := time.NewTimer(10 * time.Minute)
	defer timer.Stop()
	buf := make([]byte, 32768)
	for {
		select {
		case <-stop:
			// Should not happen under the new contract: Exec refuses while a
			// live job exists. Kept as a safety net.
			m.finishJob(hid, mkInterim(StatusRunning, out.String()))
			return
		default:
		}
		n, rerr := m.readSession(s, agentID, alias, 500*time.Millisecond, buf)
		if rerr != nil {
			if rerr.Error() == "timeout" {
				// No data yet; re-check marker/timer.
			} else {
				m.finishJob(hid, ExecResult{Status: StatusError, ExitCode: InterimExitCode, Output: "session lost", HandleID: hid})
				return
			}
		}
		if n > 0 {
			out.Write(buf[:n])
			if out.Len() > MaxOutputBytes+65536 {
				b := out.Bytes()
				out.Reset()
				out.Write(b[len(b)-MaxOutputBytes:])
			}
		}
		if body, code, ok := tryParseMarker(cleanOutput(out.String()), endMarker); ok {
			m.finishJob(hid, mkFinal(body, code))
			return
		}
		select {
		case <-timer.C:
			m.finishJob(hid, mkInterim(StatusRunning, out.String()))
			return
		default:
		}
		m.claimJob(hid)
	}
}

func (m *Mux) storeJob(hid, agentID, alias, command string, res ExecResult) {
	m.storeJobEx(hid, agentID, alias, command, res, res.SessionID, res.NewSession)
}

func (m *Mux) storeJobEx(hid, agentID, alias, command string, res ExecResult, sessionID string, newSession bool) {
	m.jobsMu.Lock()
	defer m.jobsMu.Unlock()
	terminal := isTerminalStatus(res.Status)
	done := make(chan struct{})
	if terminal {
		close(done)
	}
	m.jobs[hid] = &job{id: hid, agentID: agentID, alias: alias, command: command, updatedAt: time.Now(), terminal: terminal, done: done, result: res, sessionID: sessionID, newSession: newSession}
}

func (m *Mux) finishJob(hid string, res ExecResult) {
	m.jobsMu.Lock()
	defer m.jobsMu.Unlock()
	if j, ok := m.jobs[hid]; ok {
		j.result = res
		j.updatedAt = time.Now()
		if isTerminalStatus(res.Status) && !j.terminal {
			j.terminal = true
			close(j.done)
		}
	}
}

// liveJobFor returns the handle of a non-terminal job owned by agentID on
// alias, or "" if the server is free for a new command.
func (m *Mux) liveJobFor(agentID, alias string) string {
	m.jobsMu.Lock()
	defer m.jobsMu.Unlock()
	for _, j := range m.jobs {
		if j.agentID == agentID && j.alias == alias && !j.terminal {
			return j.id
		}
	}
	return ""
}

func (m *Mux) ownsJob(hid, agentID string) bool {
	m.jobsMu.Lock()
	defer m.jobsMu.Unlock()
	j, ok := m.jobs[hid]
	return ok && j.agentID == agentID
}

func (m *Mux) jobOwnedLocked(hid string) bool { return false }

func (m *Mux) claimJob(hid string) {
	m.jobsMu.Lock()
	defer m.jobsMu.Unlock()
	if j, ok := m.jobs[hid]; ok {
		j.updatedAt = time.Now()
	}
}

func (m *Mux) pollOwned(hid, agentID string) (ExecResult, bool) {
	m.jobsMu.Lock()
	defer m.jobsMu.Unlock()
	j, ok := m.jobs[hid]
	if !ok || j.agentID != agentID {
		return ExecResult{}, false
	}
	return j.result, true
}

func (m *Mux) Poll(hid, agentID string) (ExecResult, bool) {
	m.jobsMu.Lock()
	defer m.jobsMu.Unlock()
	j, ok := m.jobs[hid]
	if !ok || j.agentID != agentID {
		return ExecResult{}, false
	}
	return j.result, true
}

// PollWait blocks until the job reaches a terminal status or wait elapses.
// It returns the latest snapshot; done is true only on a terminal status.
func (m *Mux) PollWait(hid, agentID string, wait time.Duration) (ExecResult, bool, bool) {
	deadline := time.Now().Add(wait)
	m.jobsMu.Lock()
	j, ok := m.jobs[hid]
	if !ok || j.agentID != agentID {
		m.jobsMu.Unlock()
		return ExecResult{}, false, false
	}
	if j.terminal || isTerminalStatus(j.result.Status) {
		res := j.result
		m.jobsMu.Unlock()
		return res, true, true
	}
	done := j.done
	m.jobsMu.Unlock()
	for {
		remain := time.Until(deadline)
		if remain <= 0 {
			res, ok := m.Poll(hid, agentID)
			return res, ok, false
		}
		if remain > 500*time.Millisecond {
			remain = 500 * time.Millisecond
		}
		select {
		case <-done:
			res, ok := m.Poll(hid, agentID)
			if !ok {
				return ExecResult{}, false, false
			}
			if isTerminalStatus(res.Status) {
				return res, true, true
			}
			m.jobsMu.Lock()
			if j2, ok2 := m.jobs[hid]; ok2 && !j2.terminal {
				done = j2.done
			}
			m.jobsMu.Unlock()
		case <-time.After(remain):
		}
	}
}

func (m *Mux) sendBreak(s *session) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.isClosed() {
		return
	}
	_, _ = s.stdin.Write([]byte{0x03})
}

func (m *Mux) Interrupt(agentID, alias, hid string) error {
	s, ok := m.lookupSession(agentID, alias)
	if !ok {
		return fmt.Errorf("no such session")
	}
	if hid != "" {
		if !m.ownsJob(hid, agentID) {
			return fmt.Errorf("unknown handle_id (expired or never issued)")
		}
	}
	m.sendBreak(s)
	return nil
}

func (m *Mux) HasSession(agentID, alias string) bool {
	_, ok := m.lookupSession(agentID, alias)
	return ok
}

func (m *Mux) CloseSession(agentID, alias string) {
	m.abortJobs(agentID, alias)
	m.dropSession(agentID, alias)
}

// abortJobs marks every live job on (agentID, alias) as aborted so a later poll
// does not pretend the command is still running on a shell that no longer
// exists. The marker is terminal and carries no handle (nothing to poll for).
func (m *Mux) abortJobs(agentID, alias string) {
	m.jobsMu.Lock()
	defer m.jobsMu.Unlock()
	for _, j := range m.jobs {
		if j.agentID == agentID && j.alias == alias && !j.terminal {
			j.terminal = true
			j.result = ExecResult{Status: StatusError, ExitCode: InterimExitCode, Output: "aborted: shell closed by sms_ssh_close"}
			j.updatedAt = time.Now()
			select {
			case <-j.done:
			default:
				close(j.done)
			}
		}
	}
}

// CloseServerSessions drops every cached shell for alias so the next call
// reconnects with the server's updated credentials.
func (m *Mux) CloseServerSessions(alias string) {
	var stale []*session
	m.mu.Lock()
	for k, s := range m.sessions {
		parts := strings.SplitN(k, "\x00", 2)
		if len(parts) == 2 && parts[1] == alias {
			stale = append(stale, s)
			delete(m.sessions, k)
		}
	}
	m.mu.Unlock()
	for _, s := range stale {
		s.close()
	}
}

func (m *Mux) dropSession(agentID, alias string) {
	key := agentID + "\x00" + alias
	m.mu.Lock()
	s, ok := m.sessions[key]
	if ok {
		delete(m.sessions, key)
	}
	m.mu.Unlock()
	if ok {
		s.close()
	}
}

func (m *Mux) ListSessions() []map[string]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []map[string]string
	for k, s := range m.sessions {
		s.mu.Lock()
		last := s.lastUse.Format(time.RFC3339)
		s.mu.Unlock()
		parts := strings.SplitN(k, "\x00", 2)
		out = append(out, map[string]string{"agent_id": parts[0], "server": parts[1], "last_use": last})
	}
	return out
}

func (m *Mux) SFTPRead(agentID, alias, path string, offset, limit int64) ([]byte, error) {
	sv, err := m.st.GetServer(alias)
	if err != nil {
		return nil, err
	}
	cfg, err := m.dialConfig(sv)
	if err != nil {
		return nil, err
	}
	client, err := ssh.Dial("tcp", fmt.Sprintf("%s:%d", sv.Host, sv.Port), cfg)
	if err != nil {
		return nil, err
	}
	defer client.Close()
	sc, err := sftp.NewClient(client)
	if err != nil {
		return nil, err
	}
	defer sc.Close()
	f, err := sc.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if offset < 0 {
		offset = 0
	}
	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return nil, err
		}
	}
	max := int64(MaxSFTPBytes)
	if limit > 0 && limit < max {
		max = limit
	}
	lim := io.LimitReader(f, max+1)
	b, err := io.ReadAll(lim)
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, fmt.Errorf("slice too large (>%d bytes); use a smaller limit", max)
	}
	return b, nil
}

func (m *Mux) SFTPWrite(agentID, alias, path string, data []byte, appendMode, makeDirs bool, perm uint32) error {
	if len(data) > MaxSFTPBytes {
		return fmt.Errorf("content too large (>2MB)")
	}
	sv, err := m.st.GetServer(alias)
	if err != nil {
		return err
	}
	cfg, err := m.dialConfig(sv)
	if err != nil {
		return err
	}
	client, err := ssh.Dial("tcp", fmt.Sprintf("%s:%d", sv.Host, sv.Port), cfg)
	if err != nil {
		return err
	}
	defer client.Close()
	sc, err := sftp.NewClient(client)
	if err != nil {
		return err
	}
	defer sc.Close()
	if makeDirs {
		dir := path
		if i := strings.LastIndex(path, "/"); i > 0 {
			dir = path[:i]
			_ = sc.MkdirAll(dir)
		}
	}
	if appendMode {
		f, err := sc.OpenFile(path, 0x01|0x08|0x400)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = f.Write(data)
		return err
	}
	f, err := sc.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Write(data); err != nil {
		return err
	}
	if perm != 0 {
		_ = sc.Chmod(path, os.FileMode(perm))
	}
	return nil
}

func cleanOutput(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	i := 0
	for i < len(s) {
		c := s[i]
		if c == 0x1b && i+1 < len(s) {
			nxt := s[i+1]
			if nxt == ']' || nxt == 'P' || nxt == '_' || nxt == 'X' || nxt == '^' {
				j := i + 2
				for j < len(s) {
					if s[j] == 0x07 {
						j++
						break
					}
					if s[j] == 0x1b && j+1 < len(s) && s[j+1] == '\\' {
						j += 2
						break
					}
					j++
				}
				i = j
				continue
			}
			if nxt == '\\' {
				i += 2
				continue
			}
		}
		if c == 0x9d || c == 0x9e || c == 0x9f {
			j := i + 1
			for j < len(s) {
				if s[j] == 0x07 || s[j] == 0x9c {
					j++
					break
				}
				if s[j] == 0x1b && j+1 < len(s) && s[j+1] == '\\' {
					j += 2
					break
				}
				j++
			}
			i = j
			continue
		}
		if c == 0x9b {
			j := i + 1
			for j < len(s) && (s[j] < 0x40 || s[j] > 0x7e) {
				j++
			}
			if j < len(s) {
				j++
			}
			i = j
			continue
		}
		if c == 0x9c {
			i++
			continue
		}
		if c == 0x1b && i+1 < len(s) && s[i+1] == '[' {
			j := i + 2
			for j < len(s) && ((s[j] >= '0' && s[j] <= '9') || s[j] == ';' || s[j] == '?' || s[j] == '!') {
				j++
			}
			if j < len(s) {
				j++
			}
			i = j
			continue
		}
		if c == 0x1b && i+1 < len(s) && (s[i+1] == '(' || s[i+1] == ')' || s[i+1] == '=' || s[i+1] == '>') {
			i += 3
			continue
		}
		if c == '\r' {
			if i+1 < len(s) && s[i+1] == '\n' {
				b.WriteByte('\n')
				i += 2
				continue
			}
			b.WriteByte('\n')
			i++
			continue
		}
		if c == 0x07 || c == 0x00 || c == 0x0f {
			i++
			continue
		}
		b.WriteByte(c)
		i++
	}
	return b.String()
}

func stripANSI(s string) string { return cleanOutput(s) }

func buildWrapped(endMarker, command string) string {
	enc := base64.StdEncoding.EncodeToString([]byte(command))
	startVar := "S=\"__SMS_S__" + endMarker + "\"; E=\"__SMS_E__" + endMarker + "\"; "
	// The command is evaluated in the persistent shell itself (no $(...) around
	// eval) so cd/export/umask survive across calls. Only the base64 decode is a
	// command substitution. The EXIT trap covers commands that call exit, which
	// terminates the shell; the session layer rebuilds on the next call.
	trap := "trap '__SMS_TRC=$?; echo; echo \"$E:$__SMS_TRC\"; echo' EXIT; "
	payload := "C=$(echo " + enc + "|base64 -d); " + trap + "echo \"$S\"; eval \"$C\" 2>&1; __SMS_RC=$?; trap - EXIT; printf '\\n__SMS_CWD__'; pwd; echo; echo \"$E:$__SMS_RC\"; echo\n"
	return "echo; set +e; " + startVar + payload
}

func decodeWrapped(t interface {
	Fatalf(string, ...any)
}, wrapped string) string {
	const marker = "C=$(echo "
	i := 0
	for {
		j := strings.Index(wrapped[i:], marker)
		if j < 0 {
			t.Fatalf("no base64 payload in wrapped: %q", wrapped)
		}
		i += j + len(marker)
		k := strings.Index(wrapped[i:], "|base64 -d)")
		if k < 0 {
			t.Fatalf("bad payload terminator: %q", wrapped)
		}
		enc := strings.TrimSpace(wrapped[i : i+k])
		b, err := base64.StdEncoding.DecodeString(enc)
		if err != nil {
			t.Fatalf("bad base64: %v", err)
		}
		return string(b)
	}
}

func tryParseMarker(text, endMarker string) (string, int, bool) {
	startMark := "__SMS_S__" + endMarker
	endMark := "__SMS_E__" + endMarker
	var bodyLines []string
	inBody := false
	for _, line := range strings.Split(text, "\n") {
		t := strings.TrimRight(line, "\r")
		if idx := indexWholeToken(t, startMark); idx >= 0 {
			afterStart := t[idx+len(startMark):]
			if strings.TrimSpace(afterStart) != "" {
				continue
			}
			before := strings.TrimSpace(t[:idx])
			if before != "" && before != "echo" && before != ";" {
				continue
			}
			bodyLines = nil
			inBody = true
			continue
		}
		if inBody {
			if idx := indexWholeToken(t, endMark); idx >= 0 {
				after := strings.TrimSpace(t[idx+len(endMark):])
				if !strings.HasPrefix(after, ":") {
					continue
				}
				fields := strings.Fields(strings.TrimSpace(strings.TrimPrefix(after, ":")))
				if len(fields) == 0 {
					continue
				}
				code, err := strconv.Atoi(fields[0])
				if err != nil {
					continue
				}
				prefix := strings.TrimSpace(t[:idx])
				body := strings.Join(bodyLines, "\n")
				if prefix != "" {
					if body != "" {
						body += "\n"
					}
					body += prefix
				}
				body = stripANSI(strings.Trim(body, "\r\n "))
				return stripCwdMarker(body), code, true
			}
			bodyLines = append(bodyLines, t)
		}
	}
	return "", 0, false
}

func indexWholeToken(line, token string) int {
	idx := strings.Index(line, token)
	if idx < 0 {
		return -1
	}
	if idx > 0 {
		prev := line[idx-1]
		if prev != '\n' && prev != '\r' && prev != ' ' && prev != '\t' && prev != ';' {
			return -1
		}
	}
	return idx
}

func finalizeOutput(raw, endMarker string) string {
	if body, _, ok := tryParseMarker(cleanOutput(raw), endMarker); ok {
		return body
	}
	text := cleanOutput(raw)
	// Drop the echoed input line(s) so partial output is readable.
	lines := strings.Split(text, "\n")
	keep := lines[:0]
	for _, ln := range lines {
		t := strings.TrimSpace(ln)
		if strings.Contains(t, "__SMS_S__"+endMarker) || strings.Contains(t, "__SMS_E__"+endMarker) {
			continue
		}
		if strings.HasPrefix(t, "echo __SMS_") {
			continue
		}
		keep = append(keep, ln)
	}
	out := strings.Trim(strings.Join(keep, "\n"), "\r\n ")
	if out == "" {
		return "(waiting for output...)"
	}
	return out
}

func truncInline(s string) (string, bool) {
	r := []rune(s)
	if len(r) <= MaxInlineRunes {
		return s, false
	}
	return string(r[:MaxInlineRunes]), true
}

func truncTotal(s string) int {
	return len([]rune(cleanOutput(s)))
}

func minDur(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}
