package sshmux

import (
	"strings"
	"testing"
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

func TestTruncInlineRuneSafe(t *testing.T) {
	s := strings.Repeat("汉", MaxInlineBytes+10)
	got := truncInline(s)
	if len([]rune(got)) != MaxInlineBytes {
		t.Fatalf("rune length = %d, want %d", len([]rune(got)), MaxInlineBytes)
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
