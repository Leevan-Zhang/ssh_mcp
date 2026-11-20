package sshmux

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Leevan-Zhang/ssh_mcp/internal/store"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

const (
	DefaultIOTimeout  = 10 * time.Second
	MaxWaitPerCall    = 50 * time.Second
	MaxOutputBytes    = 2 << 20
	MaxInlineBytes    = 32 << 10
	MaxSFTPBytes      = 2 << 20
	idleReapAfter     = 30 * time.Minute
	maxLineKeep       = 20000
	endMarkerPrefix   = "__SMS_END_"
	startMarkerPrefix = "__SMS_START_"
)

type ExecResult struct {
	Status    string `json:"status"`
	ExitCode  int    `json:"exit_code"`
	Output    string `json:"output"`
	Stderr    string `json:"stderr"`
	Truncated bool   `json:"truncated"`
	HandleID  string `json:"handle_id"`
}

type job struct {
	id       string
	agentID  string
	alias    string
	command  string
	deadline time.Time
	done     chan struct{}
	result   ExecResult
	err      error
	cancel   chan struct{}
}

type session struct {
	key     string
	client  *ssh.Client
	sess    *ssh.Session
	stdin   io.WriteCloser
	stdout  io.Reader
	mu      sync.Mutex
	lastUse time.Time
	closed  bool
	// frames carries stdout chunks from the single pump goroutine.
	frames chan []byte
	// pumpErr holds the pump's terminal error, if any.
	pumpErr chan error
}

type Mux struct {
	st        *store.Store
	mu        sync.Mutex
	sessions  map[string]*session
	jobs      map[string]*job
	seq       uint64
	authCache map[string]*ssh.ClientConfig
	authMu    sync.Mutex
	stopCh    chan struct{}
}

func New(st *store.Store) *Mux {
	m := &Mux{st: st, sessions: map[string]*session{}, jobs: map[string]*job{}, stopCh: make(chan struct{})}
	go m.reaper()
	return m
}

func (m *Mux) Close() {
	close(m.stopCh)
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.sessions {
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
			m.mu.Lock()
			for k, s := range m.sessions {
				s.mu.Lock()
				idle := time.Since(s.lastUse)
				s.mu.Unlock()
				if idle > idleReapAfter {
					s.close()
					delete(m.sessions, k)
				}
			}
			m.mu.Unlock()
		}
	}
}

func (s *session) close() {
	if s.closed {
		return
	}
	s.closed = true
	if s.stdin != nil {
		s.stdin.Close()
	}
	if s.sess != nil {
		s.sess.Close()
	}
	if s.client != nil {
		s.client.Close()
	}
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

func (m *Mux) getSession(agentID, alias string) (*session, error) {
	key := agentID + "\x00" + alias
	m.mu.Lock()
	defer m.mu.Unlock()
	if s, ok := m.sessions[key]; ok {
		s.mu.Lock()
		closed := s.closed
		s.mu.Unlock()
		if !closed {
			s.mu.Lock()
			s.lastUse = time.Now()
			s.mu.Unlock()
			return s, nil
		}
		delete(m.sessions, key)
	}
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
	s := &session{key: key, client: client, sess: ch, stdin: stdin, stdout: stdout, lastUse: time.Now()}
	s.startPump()
	m.sessions[key] = s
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
	select {
	case chunk, ok := <-s.frames:
		if !ok {
			select {
			case err := <-s.pumpErr:
				return 0, err
			default:
				return 0, io.EOF
			}
		}
		return copy(buf, chunk), nil
	case err := <-s.pumpErr:
		return 0, err
	case <-time.After(d):
		return 0, fmt.Errorf("timeout")
	}
}

func (s *session) drain(stdout io.Reader) {
	buf := make([]byte, 32768)
	for {
		n, err := stdout.Read(buf)
		if n > 0 {
			frameBus.publish(s.key, buf[:n])
		}
		if err != nil {
			frameBus.close(s.key)
			return
		}
	}
}

type frameHub struct {
	mu   sync.Mutex
	subs map[string][]chan []byte
}

var frameBus = &frameHub{subs: map[string][]chan []byte{}}

func (h *frameHub) publish(key string, b []byte) {
	cp := append([]byte(nil), b...)
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, ch := range h.subs[key] {
		select {
		case ch <- cp:
		default:
		}
	}
}

func (h *frameHub) subscribe(key string) (chan []byte, func()) {
	ch := make(chan []byte, 256)
	h.mu.Lock()
	h.subs[key] = append(h.subs[key], ch)
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		subs := h.subs[key]
		for i, c := range subs {
			if c == ch {
				h.subs[key] = append(subs[:i], subs[i+1:]...)
				break
			}
		}
	}
}

func (h *frameHub) close(key string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, ch := range h.subs[key] {
		close(ch)
	}
	delete(h.subs, key)
}

func (m *Mux) Exec(agentID, alias, command string, ioTimeout, runtimeTimeout time.Duration) ExecResult {
	if ioTimeout <= 0 {
		ioTimeout = DefaultIOTimeout
	}
	s, err := m.getSession(agentID, alias)
	if err != nil {
		return ExecResult{Status: "error", Output: err.Error()}
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	m.mu.Lock()
	m.seq++
	hid := fmt.Sprintf("%d", time.Now().UnixNano())
	m.mu.Unlock()

	endMarker := "SMSEND" + hid
	cleanCmd := strings.ReplaceAll(command, "\n", " ")
	wrapped := "echo; echo __SMS_S__" + endMarker + "; { " + cleanCmd + "; } 2>&1; __SMS_RC=$?; echo __SMS_E__" + endMarker + ":$__SMS_RC; echo\n"

	// Drain any stale output left by previous reads.
	drainBuf := make([]byte, 32768)
	for {
		n, derr := readWithTimeout(s, 100*time.Millisecond, drainBuf)
		if n <= 0 || derr != nil {
			break
		}
	}

	s.lastUse = time.Now()
	if _, werr := io.WriteString(s.stdin, wrapped); werr != nil {
		err = werr
		s.mu.Unlock()
		m.dropSession(agentID, alias)
		s.mu.Lock()
		return ExecResult{Status: "error", Output: err.Error(), HandleID: hid}
	}

	deadline := time.Now().Add(MaxWaitPerCall)
	var hardDeadline time.Time
	if runtimeTimeout > 0 {
		hardDeadline = time.Now().Add(runtimeTimeout)
	}
	var out bytes.Buffer
	buf := make([]byte, 32768)
	lastData := time.Now()

	for {
		now := time.Now()
		if !hardDeadline.IsZero() && now.After(hardDeadline) {
			s.mu.Unlock()
			m.Interrupt(agentID, alias, "")
			s.mu.Lock()
			res := ExecResult{Status: "runtime_timeout", Output: truncInline(finalizeOutput(out.String(), endMarker)), HandleID: hid}
			m.storeJob(hid, agentID, alias, command, res)
			return res
		}
		if now.After(deadline) {
			s.mu.Unlock()
			go m.pollBackground(s, agentID, alias, hid, endMarker, out.String())
			s.mu.Lock()
			res := ExecResult{Status: "running", Output: truncInline(finalizeOutput(out.String(), endMarker)), HandleID: hid}
			m.storeJob(hid, agentID, alias, command, res)
			return res
		}
		if now.Sub(lastData) > ioTimeout && out.Len() > 0 {
			s.mu.Unlock()
			go m.pollBackground(s, agentID, alias, hid, endMarker, out.String())
			s.mu.Lock()
			res := ExecResult{Status: "running", Output: truncInline(finalizeOutput(out.String(), endMarker)), HandleID: hid}
			m.storeJob(hid, agentID, alias, command, res)
			return res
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
			m.dropSession(agentID, alias)
			return ExecResult{Status: "error", Output: "session closed", HandleID: hid}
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
				res := ExecResult{Status: "success", ExitCode: code, Output: truncInline(body), HandleID: hid}
				if code != 0 {
					res.Status = "command_failed"
				}
				m.storeJob(hid, agentID, alias, command, res)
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

func (m *Mux) pollBackground(s *session, agentID, alias, hid, endMarker, prefix string) {
	var out bytes.Buffer
	out.WriteString(prefix)
	timer := time.NewTimer(10 * time.Minute)
	defer timer.Stop()
	buf := make([]byte, 32768)
	for {
		n, rerr := m.readSession(s, agentID, alias, 2*time.Second, buf)
		if rerr != nil {
			if rerr.Error() == "timeout" {
				// No data yet; re-check marker/timer.
			} else {
				m.finishJob(hid, ExecResult{Status: "error", Output: "session lost", HandleID: hid})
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
			res := ExecResult{Status: "success", ExitCode: code, Output: truncInline(body), HandleID: hid}
			if code != 0 {
				res.Status = "command_failed"
			}
			m.finishJob(hid, res)
			return
		}
		select {
		case <-timer.C:
			m.finishJob(hid, ExecResult{Status: "running", Output: truncInline(finalizeOutput(out.String(), endMarker)), HandleID: hid})
			return
		default:
		}
	}
}

func (m *Mux) storeJob(hid, agentID, alias, command string, res ExecResult) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.jobs[hid] = &job{id: hid, agentID: agentID, alias: alias, command: command, result: res, done: make(chan struct{})}
	close(m.jobs[hid].done)
}

func (m *Mux) finishJob(hid string, res ExecResult) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if j, ok := m.jobs[hid]; ok {
		j.result = res
	}
}

func (m *Mux) Poll(hid string) (ExecResult, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.jobs[hid]
	if !ok {
		return ExecResult{}, false
	}
	return j.result, true
}

func (m *Mux) Interrupt(agentID, alias, hid string) error {
	s, err := m.getSession(agentID, alias)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.stdin.Write([]byte{0x03}); err != nil {
		return err
	}
	// Give the shell a moment to die, then flush stale frames so the next
	// Exec starts from a clean slate.
	time.Sleep(300 * time.Millisecond)
	for {
		select {
		case <-s.frames:
		default:
			return nil
		}
	}
}

func (m *Mux) CloseSession(agentID, alias string) {
	m.dropSession(agentID, alias)
}

func (m *Mux) dropSession(agentID, alias string) {
	key := agentID + "\x00" + alias
	m.mu.Lock()
	defer m.mu.Unlock()
	if s, ok := m.sessions[key]; ok {
		s.close()
		delete(m.sessions, key)
	}
	frameBus.close(key)
}

func (m *Mux) killSession(agentID, alias string) {
	m.Interrupt(agentID, alias, "")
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

func (m *Mux) SFTPRead(agentID, alias, path string) ([]byte, error) {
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
	lim := io.LimitReader(f, MaxSFTPBytes+1)
	b, err := io.ReadAll(lim)
	if err != nil {
		return nil, err
	}
	if len(b) > MaxSFTPBytes {
		return nil, fmt.Errorf("file too large (>2MB)")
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
	flag := 0
	if appendMode {
		f, err := sc.OpenFile(path, 0x01|0x08|0x400)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = f.Write(data)
		return err
	}
	_ = flag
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

func stripInputEcho(body, wrapped string) string {
	lines := strings.Split(body, "\n")
	if len(lines) == 0 {
		return body
	}
	// Drop the echoed wrapped command: it starts with "printf" and holds SMSEND.
	start := 0
	for i, ln := range lines {
		t := strings.TrimSpace(ln)
		if strings.HasPrefix(t, "printf") && strings.Contains(t, "SMSEND") {
			start = i + 1
			break
		}
		if strings.HasPrefix(t, "{ ") && strings.HasSuffix(t, "2>&1;") || strings.HasPrefix(t, "__SMS_RC=") {
			continue
		}
	}
	// Also drop a leading line that is exactly the echoed printf prefix.
	out := strings.Join(lines[start:], "\n")
	out = strings.Trim(out, "\r\n ")
	// Drop well-known shell setup noise lines if they leak in.
	keep := []string{}
	for _, ln := range strings.Split(out, "\n") {
		t := strings.TrimSpace(ln)
		if strings.HasPrefix(t, "export TERM=") || strings.HasPrefix(t, "PS1=") || strings.HasPrefix(t, "PROMPT=") || strings.HasPrefix(t, "RPROMPT=") || strings.HasPrefix(t, "precmd(") || strings.HasPrefix(t, "preexec(") {
			continue
		}
		keep = append(keep, ln)
	}
	return strings.Trim(strings.Join(keep, "\n"), "\r\n ")
}

func cleanOutput(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	i := 0
	for i < len(s) {
		c := s[i]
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

func tryParseMarker(text, endMarker string) (string, int, bool) {
	startMark := "__SMS_S__" + endMarker
	// The PTY echoes our input line, which itself contains both markers on
	// ONE line (echo ...; ...; echo ...). Real marker output from the remote
	// echo commands sits alone on its own line, so require a newline before
	// (and search from the end to skip the echo).
	realIdx := -1
	search := text
	for {
		i := strings.LastIndex(search, startMark)
		if i < 0 {
			break
		}
		if i > 0 && (search[i-1] == '\n' || search[i-1] == '\r') {
			realIdx = i
			break
		}
		search = search[:i]
	}
	if realIdx < 0 {
		return "", 0, false
	}
	after := search[realIdx+len(startMark):]
	endTag := "__SMS_E__" + endMarker + ":"
	j := strings.Index(after, endTag)
	if j < 0 {
		return "", 0, false
	}
	content := strings.Trim(after[:j], "\r\n ")
	rest := after[j+len(endTag):]
	codeStr := rest
	if nl := strings.IndexAny(rest, "\r\n"); nl >= 0 {
		codeStr = rest[:nl]
	}
	code := 0
	if c, err := strconv.Atoi(strings.Trim(strings.TrimPrefix(strings.TrimSpace(codeStr), ":"), "\r\n ")); err == nil {
		code = c
	}
	return stripANSI(content), code, true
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
		if strings.Contains(t, "__SMS_S__SMSEND") || strings.Contains(t, "__SMS_E__SMSEND") {
			continue
		}
		if strings.HasPrefix(t, "echo __SMS_") {
			continue
		}
		keep = append(keep, ln)
	}
	_ = keep
	out := strings.Trim(strings.Join(keep, "\n"), "\r\n ")
	if out == "" {
		return "(waiting for output...)"
	}
	return out
}

func truncInline(s string) string {
	if len(s) > MaxInlineBytes {
		return s[len(s)-MaxInlineBytes:]
	}
	return s
}

func minDur(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}
