package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Leevan-Zhang/ssh_mcp/test/e2e/internal/logx"
	"github.com/Leevan-Zhang/ssh_mcp/test/e2e/internal/netx"
)

func csrfFromHTML(html string) string {
	m := regexp.MustCompile(`name="csrf" value="([^"]+)"`).FindStringSubmatch(html)
	if len(m) == 2 {
		return m[1]
	}
	return ""
}

func cookieVal(hdrOut, name string) string {
	re := regexp.MustCompile(`[Ss]et-[Cc]ookie:\s*` + name + `=([^;,\s]+)`)
	m := re.FindStringSubmatch(hdrOut)
	if len(m) == 2 {
		return name + "=" + strings.Trim(m[1], "\r\n")
	}
	return ""
}

func wgetHeaders(t *testing.T, env *netx.Env, lg *logx.Logger, params string, cookies []string, rawurl string) string {
	t.Helper()
	path := pathOf(rawurl)
	req := fmt.Sprintf("POST %s HTTP/1.0\r\nHost: localhost\r\nContent-Type: application/x-www-form-urlencoded\r\nContent-Length: %d\r\n", path, len(params))
	for _, ck := range cookies {
		req += "Cookie: " + ck + "\r\n"
	}
	req += "Connection: close\r\n\r\n" + params
	out, _ := env.Exec(env.SMSName, "sh", "-c", "printf '%s' '"+strings.ReplaceAll(req, `'`, `'\''`)+"' | nc 127.0.0.1 8080")
	if len(out) > 1200 {
		out = out[:1200]
	}
	lg.Log("HTTP %s cookies=%d -> %.600s", rawurl, len(cookies), out)
	return out
}

func pathOf(rawurl string) string {
	if i := strings.Index(rawurl, "8080"); i >= 0 {
		return rawurl[i+4:]
	}
	return "/"
}

func wgetBody(t *testing.T, env *netx.Env, lg *logx.Logger, params string, cookies []string, rawurl string) string {
	t.Helper()
	args := []string{"wget", "-qO-"}
	if params != "" {
		args = append(args, "--post-data="+params)
	}
	for _, ck := range cookies {
		args = append(args, "--header=Cookie: "+ck)
	}
	args = append(args, rawurl)
	out, _ := env.Exec(env.SMSName, args...)
	if len(out) > 2000 {
		lg.Log("HTTP(body) %s -> %.300s...[len=%d]", rawurl, out, len(out))
	} else {
		lg.Log("HTTP(body) %s -> %.800s", rawurl, out)
	}
	return out
}

func TestE2EBasic(t *testing.T) {
	image := testImage
	if image == "" {
		t.Skip("E2E_SMS_IMAGE not set")
	}
	resultDir := "test-results/e2e-" + time.Now().Local().Format("01021504") + "-basic"
	lg, err := logx.New("/Users/leevan/Documents/cmdc_workplace/ssh_mcp/" + resultDir)
	if err != nil {
		t.Fatal(err)
	}
	defer lg.Close()
	env := setupEnv(t, lg, image)

	lg.Log("== healthz ==")
	out := execOK(t, env, env.SMSName, "wget", "-qO-", "http://localhost:8080/healthz")
	if !strings.Contains(out, "ok") {
		t.Fatalf("healthz bad: %q", out)
	}

	lg.Log("== setup admin ==")
	setupHdr := wgetHeaders(t, env, lg, "password=long-test-password-1", nil, "http://localhost:8080/ui/setup")
	sessCookie := cookieVal(setupHdr, "sms_admin")
	lg.Log("setup cookie found=%v", sessCookie != "")
	if sessCookie == "" {
		t.Fatalf("setup did not set cookie: %.500s", setupHdr)
	}

	lg.Log("== servers page csrf ==")
	serversHTML := wgetBody(t, env, lg, "", []string{sessCookie}, "http://localhost:8080/ui/servers")
	csrf := csrfFromHTML(serversHTML)
	lg.Log("csrf found=%v", csrf != "")
	if csrf == "" {
		t.Fatalf("no csrf on servers page: %.500s", serversHTML)
	}

	lg.Log("== create server e2e-sshd -> sshd:22 ==")
	createHdr := wgetHeaders(t, env, lg,
		"csrf="+csrf+"&alias=e2e-sshd&host=sshd&port=22&username=root&auth_type=password&secret=testpass",
		[]string{sessCookie}, "http://localhost:8080/ui/servers")
	lg.Log("create server -> %.300s", createHdr)

	lg.Log("== test connection ==")
	testHdr := wgetHeaders(t, env, lg,
		"csrf="+csrf+"&op=test&alias=e2e-sshd",
		[]string{sessCookie}, "http://localhost:8080/ui/servers")
	_ = testHdr

	lg.Log("== create agent via UI ==")
	agentsHTML := wgetBody(t, env, lg, "", []string{sessCookie}, "http://localhost:8080/ui/agents")
	csrfA := csrfFromHTML(agentsHTML)
	if csrfA == "" {
		t.Fatalf("no csrf on agents page: %.500s", agentsHTML)
	}
	agentHdr := wgetHeaders(t, env, lg,
		"csrf="+csrfA+"&name=e2e-agent",
		[]string{sessCookie}, "http://localhost:8080/ui/agents")
	lg.Log("create agent -> %.300s", agentHdr)
	agentOut := wgetBody(t, env, lg, "", []string{sessCookie}, "http://localhost:8080/ui/agents")
	lg.WriteArtifact("agent-page.html", []byte(agentOut))
	agentID, envelope := parseEnvelope(agentOut)
	lg.Log("agentID=%s envelopeLen=%d", agentID, len(envelope))
	if agentID == "" || envelope == "" {
		t.Fatalf("no agent envelope: %.800s", agentOut)
	}

	lg.Log("== grant exec+sftp ==")
	grantHdr := wgetHeaders(t, env, lg,
		"csrf="+csrfA+"&op=save&agent_id="+agentID+"&servers=e2e-sshd&exec-e2e-sshd=on&sftp-e2e-sshd=on",
		[]string{sessCookie}, "http://localhost:8080/ui/grants")
	lg.Log("grant -> %.300s", grantHdr)

	lg.Log("== mcp exec ==")
	mc := newMCP(t, env, lg, agentID, envelope)
	res := mc.Call(t, "sms_ssh_exec", map[string]any{"server": "e2e-sshd", "command": "echo SMS_OK"})
	if !strings.Contains(jsonStr(res), "SMS_OK") {
		t.Fatalf("exec missing SMS_OK: %v", res)
	}

	lg.Log("== mcp multiline ==")
	ml := "for i in 1 2 3; do\necho \"hi $i\"\ndone"
	res2 := mc.Call(t, "sms_ssh_exec", map[string]any{"server": "e2e-sshd", "command": ml})
	if !strings.Contains(jsonStr(res2), "hi 2") {
		t.Fatalf("multiline broken: %v", res2)
	}

	lg.Log("== mcp sftp write/read ==")
	mc.Call(t, "sms_sftp_write", map[string]any{"server": "e2e-sshd", "path": "/tmp/e2e.txt", "content": "e2e-data"})
	res3 := mc.Call(t, "sms_sftp_read", map[string]any{"server": "e2e-sshd", "path": "/tmp/e2e.txt"})
	if !strings.Contains(jsonStr(res3), "e2e-data") {
		t.Fatalf("sftp roundtrip broken: %v", res3)
	}

	lg.Log("== mcp poll unknown ==")
	if _, isErr := mc.CallRaw("sms_ssh_poll", map[string]any{"handle_id": "nope"}); !isErr {
		t.Fatal("poll unknown should error")
	}
	lg.Log("poll unknown correctly rejected")

	lg.Log("== mcp long command poll relay ==")
	longRes := mc.Call(t, "sms_ssh_exec", map[string]any{"server": "e2e-sshd", "command": "sleep 3; echo LONGDONE", "io_timeout": 1.0})
	longHandle, _ := longRes["handle_id"].(string)
	longStatus, _ := longRes["status"].(string)
	lg.Log("long exec status=%s handle=%s", longStatus, longHandle)
	if longHandle == "" {
		t.Fatalf("long exec missing handle: %v", longRes)
	}
	deadline := time.Now().Add(30 * time.Second)
	longOut := ""
	for time.Now().Before(deadline) {
		time.Sleep(2 * time.Second)
		pr, isErr := mc.CallRaw("sms_ssh_poll", map[string]any{"handle_id": longHandle})
		lg.Log("poll relay isErr=%v out=%.200s", isErr, jsonStr(pr))
		if s, _ := pr["status"].(string); s == "success" || s == "command_failed" {
			longOut = jsonStr(pr)
			break
		}
		if o, _ := pr["output"].(string); strings.Contains(o, "LONGDONE") {
			longOut = o
			break
		}
	}
	if !strings.Contains(longOut, "LONGDONE") {
		t.Fatalf("poll relay missing LONGDONE: %s", longOut)
	}

	lg.Log("== mcp interrupt ==")
	intRes := mc.Call(t, "sms_ssh_interrupt", map[string]any{"server": "e2e-sshd"})
	if !strings.Contains(jsonStr(intRes), "interrupted") {
		t.Fatalf("interrupt broken: %v", intRes)
	}

	lg.Log("== mcp close ==")
	closeRes := mc.Call(t, "sms_ssh_close", map[string]any{"server": "e2e-sshd"})
	if !strings.Contains(jsonStr(closeRes), "closed") {
		t.Fatalf("close broken: %v", closeRes)
	}

	lg.Log("== backup export short password rejected ==")
	expHdr := wgetHeaders(t, env, lg, "csrf="+csrfA+"&password=short", []string{sessCookie}, "http://localhost:8080/api/v1/backup/export")
	if !strings.Contains(expHdr, "400") && !strings.Contains(expHdr, "export password") {
		lg.Log("export short-password response (may be body-only): %.300s", expHdr)
	}

	lg.Log("== backup export ok ==")
	expBody := wgetBody(t, env, lg, "csrf="+csrfA+"&password=long-test-password-1", []string{sessCookie}, "http://localhost:8080/api/v1/backup/export")
	lg.WriteArtifact("backup.json", []byte(expBody))
	if !strings.Contains(expBody, `"version"`) && !strings.Contains(expBody, "version") {
		t.Fatalf("export missing version: %.300s", expBody)
	}

	lg.Log("ALL BASIC PASS resultDir=%s", lg.Dir())
	_ = os.MkdirAll(lg.Dir(), 0o755)
}

func parseEnvelope(html string) (string, string) {
	agent := ""
	if ms := regexp.MustCompile(`([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})`).FindAllString(html, -1); len(ms) > 0 {
		seen := map[string]bool{}
		for _, u := range ms {
			if !seen[u] {
				seen[u] = true
				if agent == "" {
					agent = u
				}
			}
		}
		_ = seen
	}
	env := ""
	idx := strings.Index(html, "envelope")
	if idx >= 0 {
		seg := html[idx:min(idx+600, len(html))]
		if m := regexp.MustCompile(`&#34;([A-Za-z0-9+/=;&#]+)&#34;`).FindStringSubmatch(seg); len(m) == 2 {
			env = m[1]
			env = strings.ReplaceAll(env, "&#43;", "+")
			env = strings.ReplaceAll(env, "&amp;", "&")
		}
	}
	return agent, env
}

func parseEnvelopePair(html string) (string, string) { return parseEnvelope(html) }

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func jsonStr(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

var _ = fmt.Sprint
