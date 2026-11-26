package sshmux

import (
	"io"
	"strings"
	"testing"
	"time"
)

// fakePump builds a session whose frame channel and error channel are both
// ready, the ordering that used to make readWithTimeout drop buffered output.
func fakePump(frames []string, termErr error) *session {
	s := &session{frames: make(chan []byte, 8), pumpErr: make(chan error, 1)}
	for _, f := range frames {
		s.frames <- []byte(f)
	}
	if termErr != nil {
		s.pumpErr <- termErr
	}
	close(s.frames)
	return s
}

func TestReadWithTimeoutDeliversBufferedFramesBeforeError(t *testing.T) {
	s := fakePump([]string{"hello", "world"}, io.EOF)
	var got strings.Builder
	buf := make([]byte, 1024)
	for i := 0; i < 2; i++ {
		n, err := readWithTimeout(s, time.Second, buf)
		if err != nil {
			t.Fatalf("read %d failed before draining buffered frames: %v", i, err)
		}
		got.Write(buf[:n])
	}
	if got.String() != "helloworld" {
		t.Fatalf("buffered frames lost: %q", got.String())
	}
	if _, err := readWithTimeout(s, time.Second, buf); err == nil {
		t.Fatal("expected terminal error after frames are drained")
	}
}

// TestClaimJobExtendsTTL guards long background commands: pollBackground heartbeats
// through claimJob so jobReaper does not evict a still-running task at jobTTL.
func TestClaimJobExtendsTTL(t *testing.T) {
	m := &Mux{jobs: map[string]*job{}}
	m.storeJob("hid1", "agent", "srv", "sleep 3600", ExecResult{Status: "running", HandleID: "hid1"})

	m.jobsMu.Lock()
	m.jobs["hid1"].updatedAt = time.Now().Add(-2 * jobTTL)
	m.jobsMu.Unlock()

	m.claimJob("hid1")

	m.jobsMu.Lock()
	age := time.Since(m.jobs["hid1"].updatedAt)
	m.jobsMu.Unlock()
	if age > time.Minute {
		t.Fatalf("claimJob did not refresh updatedAt, age=%v", age)
	}
}

// TestExecReportsExitCodeWhenShellExits reproduces the router case: the command
// calls exit, the EXIT trap emits the marker, then the transport dies. The
// marker must win over a bare "session closed" error.
func TestExecReportsExitCodeWhenShellExits(t *testing.T) {
	hid := "TESTHID"
	s := fakePump([]string{
		"\n__SMS_S__" + hid + "\n",
		"\n__SMS_E__" + hid + ":7\n",
	}, io.EOF)
	var got strings.Builder
	buf := make([]byte, 1024)
	for {
		n, err := readWithTimeout(s, time.Second, buf)
		if n > 0 {
			got.Write(buf[:n])
		}
		if err != nil {
			break
		}
	}
	body, code, ok := tryParseMarker(cleanOutput(got.String()), hid)
	if !ok {
		t.Fatalf("marker lost when transport died: %q", got.String())
	}
	if code != 7 {
		t.Fatalf("exit code = %d, want 7", code)
	}
	if strings.TrimSpace(body) != "" {
		t.Fatalf("body = %q, want empty", body)
	}
}
