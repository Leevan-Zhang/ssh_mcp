//go:build unix

package sshmux

import (
	"bufio"
	"io"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// shellRunner drives a real /bin/sh the same way Mux.Exec drives a session:
// write one wrapped command, then read until that handle's end marker arrives.
type shellRunner struct {
	t     *testing.T
	cmd   *exec.Cmd
	stdin io.WriteCloser
	out   *bufio.Reader
	n     int
}

func newShellRunner(t *testing.T) *shellRunner {
	t.Helper()
	c := exec.Command("/bin/sh")
	in, err := c.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := c.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	c.Stderr = c.Stdout
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = in.Close()
		_ = c.Process.Kill()
		_ = c.Wait()
	})
	return &shellRunner{t: t, cmd: c, stdin: in, out: bufio.NewReader(stdout)}
}

// run executes command and returns the parsed body and exit code.
func (r *shellRunner) run(command string, timeout time.Duration) (string, int, bool) {
	r.t.Helper()
	hid := "TESTHID" + string(rune('A'+r.n))
	r.n++
	if _, err := io.WriteString(r.stdin, buildWrapped(hid, command)); err != nil {
		r.t.Fatalf("write %q: %v", command, err)
	}
	startMark := "__SMS_S__" + hid
	endMark := "__SMS_E__" + hid
	var raw strings.Builder
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		line, err := r.out.ReadString('\n')
		raw.WriteString(line)
		if err != nil {
			break
		}
		if strings.Contains(raw.String(), startMark) && strings.Contains(line, endMark+":") {
			break
		}
	}
	body, code, ok := tryParseMarker(cleanOutput(raw.String()), hid)
	return body, code, ok
}

// TestBuildWrappedPersistsState is the regression test for the command being
// wrapped in a command substitution, which made cd/export die with the subshell.
func TestBuildWrappedPersistsState(t *testing.T) {
	r := newShellRunner(t)

	if body, code, ok := r.run("cd /tmp && pwd", 5*time.Second); !ok || code != 0 || strings.TrimSpace(body) != "/tmp" {
		t.Fatalf("step1 cd: ok=%v code=%d body=%q", ok, code, body)
	}
	if body, code, ok := r.run("pwd", 5*time.Second); !ok || code != 0 || strings.TrimSpace(body) != "/tmp" {
		t.Fatalf("cwd did not persist across calls: ok=%v code=%d body=%q", ok, code, body)
	}
	if _, code, ok := r.run("export SMS_TEST_VAR=persisted", 5*time.Second); !ok || code != 0 {
		t.Fatalf("step3 export: ok=%v code=%d", ok, code)
	}
	if body, code, ok := r.run(`echo "V=${SMS_TEST_VAR:-unset}"`, 5*time.Second); !ok || code != 0 || !strings.Contains(body, "V=persisted") {
		t.Fatalf("env did not persist across calls: ok=%v code=%d body=%q", ok, code, body)
	}
}

func TestBuildWrappedExitCodes(t *testing.T) {
	r := newShellRunner(t)
	if _, code, ok := r.run("false", 5*time.Second); !ok || code != 1 {
		t.Fatalf("false should exit 1: ok=%v code=%d", ok, code)
	}
	if body, code, ok := r.run("echo after-false", 5*time.Second); !ok || code != 0 || !strings.Contains(body, "after-false") {
		t.Fatalf("shell unusable after non-zero exit: ok=%v code=%d body=%q", ok, code, body)
	}
}

// TestBuildWrappedStreamsOutput guards the second half of the regression: with
// the old $(...) wrapper nothing reached stdout until the command finished.
func TestBuildWrappedStreamsOutput(t *testing.T) {
	r := newShellRunner(t)
	hid := "TESTHIDSTREAM"
	if _, err := io.WriteString(r.stdin, buildWrapped(hid, "echo first; sleep 3; echo second")); err != nil {
		t.Fatal(err)
	}
	var raw strings.Builder
	deadline := time.Now().Add(2 * time.Second)
	gotFirstEarly := false
	for time.Now().Before(deadline) {
		line, err := r.out.ReadString('\n')
		raw.WriteString(line)
		if strings.Contains(line, "first") {
			gotFirstEarly = true
			break
		}
		if err != nil {
			break
		}
	}
	if !gotFirstEarly {
		t.Fatalf("output was not streamed before command completion: %q", raw.String())
	}
}

// TestBuildWrappedExitKeepsExitCode documents that a command calling exit is
// still reported with its status via the EXIT trap before the shell dies.
func TestBuildWrappedExitKeepsExitCode(t *testing.T) {
	r := newShellRunner(t)
	_, code, ok := r.run("exit 7", 5*time.Second)
	if !ok || code != 7 {
		t.Fatalf("exit 7 should report 7 via EXIT trap: ok=%v code=%d", ok, code)
	}
}
