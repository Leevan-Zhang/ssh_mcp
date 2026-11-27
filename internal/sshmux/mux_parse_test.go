package sshmux

import (
	"strings"
	"testing"
	"time"
)

func TestTryParseMarkerBasic(t *testing.T) {
	hid := "SMSENDabc123"
	text := "__SMS_S__" + hid + "\nhello\n__SMS_E__" + hid + ":0\n"
	body, code, ok := tryParseMarker(cleanOutput(text), hid)
	if !ok || body != "hello" || code != 0 {
		t.Fatalf("basic parse failed: ok=%v body=%q code=%d", ok, body, code)
	}
}

func TestTryParseMarkerNonZero(t *testing.T) {
	hid := "SMSENDabc123"
	text := "__SMS_S__" + hid + "\nboom\n__SMS_E__" + hid + ":3\n"
	body, code, ok := tryParseMarker(cleanOutput(text), hid)
	if !ok || body != "boom" || code != 3 {
		t.Fatalf("nonzero parse failed: ok=%v body=%q code=%d", ok, body, code)
	}
}

func TestTryParseMarkerEchoIgnored(t *testing.T) {
	hid := "SMSENDabc123"
	echo := `echo; set +e; S="__SMS_S__` + hid + `"; E="__SMS_E__` + hid + `"; C=$(echo ZWNobyBoaQ==|base64 -d); trap '__SMS_TRC=$?; echo; echo "$E:$__SMS_TRC"; echo' EXIT; echo "$S"; eval "$C" 2>&1; __SMS_RC=$?; trap - EXIT; echo; echo "$E:$__SMS_RC"; echo`
	text := echo + "\n__SMS_S__" + hid + "\nhi\n__SMS_E__" + hid + ":0\n"
	body, code, ok := tryParseMarker(cleanOutput(text), hid)
	if !ok || body != "hi" || code != 0 {
		t.Fatalf("echo skip failed: ok=%v body=%q code=%d", ok, body, code)
	}
}

func TestTryParseMarkerGarbageCodeRejected(t *testing.T) {
	hid := "SMSENDabc123"
	text := "__SMS_S__" + hid + "\nhi\n__SMS_E__" + hid + ":oops\n"
	if _, _, ok := tryParseMarker(cleanOutput(text), hid); ok {
		t.Fatal("garbage exit code should not parse")
	}
}

func TestTryParseMarkerMissingEnd(t *testing.T) {
	hid := "SMSENDabc123"
	text := "__SMS_S__" + hid + "\npartial\n"
	if _, _, ok := tryParseMarker(cleanOutput(text), hid); ok {
		t.Fatal("truncated frame should not parse")
	}
}

func TestTryParseMarkerEndNeedsColon(t *testing.T) {
	hid := "SMSENDabc123"
	text := "__SMS_S__" + hid + "\nhi\n__SMS_E__" + hid + "\n"
	if _, _, ok := tryParseMarker(cleanOutput(text), hid); ok {
		t.Fatal("end marker without colon should not parse")
	}
}

func TestCleanOutputOSC(t *testing.T) {
	raw := "hi\x1b]0;title\x07bye\x1b]8;;http://x\x1b\\done"
	got := cleanOutput(raw)
	if strings.Contains(got, "]0;") || strings.Contains(got, "]8;") || strings.Contains(got, "title") {
		t.Fatalf("OSC not stripped: %q", got)
	}
	if !strings.Contains(got, "hi") || !strings.Contains(got, "bye") || !strings.Contains(got, "done") {
		t.Fatalf("content lost: %q", got)
	}
}

func TestBuildWrappedCwdMarker(t *testing.T) {
	r := newShellRunner(t)
	body, code, ok := r.run("cd /tmp && pwd", 5*time.Second)
	if !ok || code != 0 {
		t.Fatalf("cwd marker run failed: ok=%v code=%d body=%q", ok, code, body)
	}
	if strings.Contains(body, "__SMS_CWD__") {
		t.Fatalf("cwd marker leaked into body: %q", body)
	}
	if strings.TrimSpace(body) != "/tmp" {
		t.Fatalf("body = %q, want /tmp", body)
	}
}

func TestFinishResultExtractsCwd(t *testing.T) {
	res := finalResult("hello\n__SMS_CWD__/tmp", 0, false)
	if res.Cwd != "/tmp" {
		t.Fatalf("cwd = %q, want /tmp", res.Cwd)
	}
	if strings.Contains(res.Output, "__SMS_CWD__") {
		t.Fatalf("marker leaked: %q", res.Output)
	}
	if strings.TrimSpace(res.Output) != "hello" {
		t.Fatalf("output = %q, want hello", res.Output)
	}
}

func TestFinishResultKeepsUnknownCwdEmpty(t *testing.T) {
	res := finalResult("hello", 0, false)
	if res.Cwd != "" {
		t.Fatalf("cwd should be empty for marker-less bodies, got %q", res.Cwd)
	}
}

func TestTruncInlineRuneSafe(t *testing.T) {
	s := strings.Repeat("汉", MaxInlineRunes+10)
	got, trunc := truncInline(s)
	if !trunc {
		t.Fatal("expected truncated=true for over-limit input")
	}
	if len([]rune(got)) != MaxInlineRunes {
		t.Fatalf("rune length = %d, want %d", len([]rune(got)), MaxInlineRunes)
	}
	if !strings.HasPrefix(s, strings.TrimSuffix(got, "")) || got != strings.Repeat("汉", MaxInlineRunes) {
		t.Fatalf("truncation must keep the head, got %q", got)
	}
}

func TestTruncInlineKeepsHead(t *testing.T) {
	s := "HEAD-" + strings.Repeat("x", MaxInlineRunes) + "-TAIL"
	got, trunc := truncInline(s)
	if !trunc {
		t.Fatal("expected truncated=true")
	}
	if !strings.HasPrefix(got, "HEAD-") {
		t.Fatalf("head lost: %q", got[:20])
	}
	if strings.Contains(got, "TAIL") {
		t.Fatalf("tail should be cut: %q", got[len(got)-20:])
	}
}

func TestFinishResultMarksTruncated(t *testing.T) {
	body := strings.Repeat("a", MaxInlineRunes+100)
	res := finalResult(body, 0, false)
	if !res.Truncated {
		t.Fatal("Truncated must be true when output is cut")
	}
	if !strings.HasPrefix(res.Output, "aaa") {
		t.Fatal("truncated output must keep the head")
	}
	if !strings.Contains(res.Output, "truncated") {
		t.Fatalf("hint line missing: %q", res.Output)
	}
	short := finalResult("ok", 0, true)
	if short.Truncated {
		t.Fatal("short output must not be marked truncated")
	}
	if !strings.HasPrefix(short.Output, "[new shell") {
		t.Fatalf("new shell notice missing: %q", short.Output)
	}
}

func TestBuildWrappedBase64RoundTrip(t *testing.T) {
	cmd := "for i in 1 2 3; do\n  echo \"hi $i\"\ndone"
	wrapped := buildWrapped("SMSENDtesthid", cmd)
	if strings.Contains(wrapped, "for i in") {
		t.Fatal("wrapped should not contain raw newlines")
	}
	body := decodeWrapped(t, wrapped)
	if body != cmd {
		t.Fatalf("base64 round trip mismatch:\n got %q\nwant %q", body, cmd)
	}
}
