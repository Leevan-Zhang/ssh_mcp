package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/Leevan-Zhang/ssh_mcp/test/e2e/internal/logx"
	"github.com/Leevan-Zhang/ssh_mcp/test/e2e/internal/netx"
)

type mcpClient struct {
	env      *netx.Env
	lg       *logx.Logger
	agentID  string
	envelope string
	sessID   string
	seq      int
}

func shellQ(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func (c *mcpClient) curl(t *testing.T, method, url string, headers map[string]string, data string, dumpHeader string) (string, string) {
	if t != nil {
		t.Helper()
	}
	script := "curl -sS -D /tmp/curl-hdr.txt -o /tmp/curl-body.txt -X " + method + " --max-time 30"
	for k, v := range headers {
		script += " -H " + shellQ(k+": "+v)
	}
	if data != "" {
		script += " --data-binary @-"
		full := "rm -f /tmp/curl-hdr.txt /tmp/curl-body.txt; cat > /tmp/curl-data.json <<'CURLDATAEOF'\n" + data + "\nCURLDATAEOF\n" + script + " " + shellQ(url) + " < /tmp/curl-data.json" + " || true; echo '---HDR---'; cat /tmp/curl-hdr.txt 2>/dev/null; echo '---BODY---'; cat /tmp/curl-body.txt 2>/dev/null"
		out, err := c.env.Exec(c.env.Client, "sh", "-c", full)
		if err != nil && t != nil {
			t.Fatalf("curl failed: %v %.300s", err, out)
		}
		parts := strings.SplitN(out, "---BODY---", 2)
		hdr, body := "", ""
		if len(parts) == 2 {
			hdr = strings.TrimPrefix(parts[0], "---HDR---")
			hdr = strings.TrimSpace(strings.ReplaceAll(hdr, "---HDR---", ""))
			body = strings.TrimSpace(parts[1])
		} else {
			body = strings.TrimSpace(out)
		}
		hdr = lastResponseHeader(hdr)
		c.lg.Log("CURL %s %s -> hdr=%.300s body=%.300s", method, url, hdr, body)
		_ = os.WriteFile(c.lg.Dir()+"/curl-debug.txt", []byte(out), 0o644)
		return body, hdr
	}
	full := "rm -f /tmp/curl-hdr.txt /tmp/curl-body.txt; " + script + " " + shellQ(url) + " || true; echo '---HDR---'; cat /tmp/curl-hdr.txt 2>/dev/null; echo '---BODY---'; cat /tmp/curl-body.txt 2>/dev/null"
	out, err := c.env.Exec(c.env.Client, "sh", "-c", full)
	if err != nil && t != nil {
		t.Fatalf("curl failed: %v %.300s", err, out)
	}
	parts := strings.SplitN(out, "---BODY---", 2)
	hdr, body := "", ""
	if len(parts) == 2 {
		hdr = strings.TrimSpace(strings.ReplaceAll(parts[0], "---HDR---", ""))
		body = strings.TrimSpace(parts[1])
	} else {
		body = strings.TrimSpace(out)
	}
	hdr = lastResponseHeader(hdr)
	c.lg.Log("CURL %s %s -> hdr=%.300s body=%.300s", method, url, hdr, body)
	return body, hdr
}

func lastResponseHeader(hdr string) string {
	hdr = strings.TrimSpace(hdr)
	idx := strings.LastIndex(hdr, "HTTP/")
	if idx > 0 {
		return strings.TrimSpace(hdr[idx:])
	}
	return hdr
}

func curlArgs(args []string, url string) string {
	parts := []string{}
	for _, a := range args {
		if strings.HasPrefix(a, "-") || a == "curl" {
			parts = append(parts, a)
		} else {
			parts = append(parts, shellQ(a))
		}
	}
	parts = append(parts, shellQ(url))
	return strings.Join(parts, " ")
}

func newMCP(t *testing.T, env *netx.Env, lg *logx.Logger, agentID, envelope string) *mcpClient {
	t.Helper()
	c := &mcpClient{env: env, lg: lg, agentID: agentID, envelope: envelope}
	body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"e2e","version":"1"}}}`
	headers := map[string]string{
		"Content-Type":   "application/json",
		"Accept":         "application/json, text/event-stream",
		"X-Agent-ID":     agentID,
		"Authorization":  "Bearer " + envelope,
		"Mcp-Session-Id": "",
	}
	delete(headers, "Mcp-Session-Id")
	resp, hdr := c.curl(t, "POST", "http://sms:8080/mcp/", headers, body, "/tmp/curl-hdr.txt")
	lg.Log("MCP init hdr=%.500s resp=%.300s", hdr, resp)
	_ = os.WriteFile(lg.Dir()+"/mcp-init-hdr.txt", []byte(hdr), 0o644)
	_ = os.WriteFile(lg.Dir()+"/mcp-init-resp.txt", []byte(resp), 0o644)
	sid := sessionFromHeader(hdr)
	if sid == "" {
		t.Fatalf("no mcp session: hdr=%.300s resp=%.300s", hdr, resp)
	}
	c.sessID = sid
	c.seq = 1
	lg.Log("MCP session=%s", sid)
	return c
}

func sessionFromHeader(hdr string) string {
	m := regexp.MustCompile(`(?im)^mcp-session-id:\s*(\S+)`).FindStringSubmatch(hdr)
	if len(m) == 2 {
		return strings.TrimSpace(m[1])
	}
	return ""
}

func (c *mcpClient) post(t *testing.T, path, body string) (string, string) {
	t.Helper()
	headers := map[string]string{
		"Content-Type":   "application/json",
		"Accept":         "application/json, text/event-stream",
		"X-Agent-ID":     c.agentID,
		"Authorization":  "Bearer " + c.envelope,
		"Mcp-Session-Id": c.sessID,
	}
	return c.curl(t, "POST", "http://sms:8080"+path, headers, body, "/tmp/curl-hdr.txt")
}

func (c *mcpClient) Call(t *testing.T, tool string, args map[string]any) map[string]any {
	t.Helper()
	res, isErr := c.CallRaw(tool, args)
	c.lg.Log("MCP %s -> %.600s", tool, jsonStr(res))
	if isErr {
		msg := ""
		if tt, ok := res["text"].(string); ok {
			msg = tt
		}
		t.Fatalf("mcp %s tool error: %s", tool, msg)
	}
	_ = os.WriteFile(c.lg.Dir()+"/mcp-"+tool+".json", []byte(jsonStr(res)), 0o644)
	return res
}

func (c *mcpClient) CallRaw(tool string, args map[string]any) (map[string]any, bool) {
	c.seq++
	payload, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": c.seq, "method": "tools/call",
		"params": map[string]any{"name": tool, "arguments": args},
	})
	resp, _ := c.postRaw("/mcp/", string(payload))
	resp = dechunk(resp)
	var r struct {
		Result struct {
			IsError           bool           `json:"isError"`
			StructuredContent map[string]any `json:"structuredContent"`
			Content           []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal([]byte(resp), &r)
	c.lg.Log("MCP %s -> %.600s", tool, resp)
	if r.Error != nil {
		return map[string]any{"error": r.Error.Message}, true
	}
	m := map[string]any{}
	for _, cc := range r.Result.Content {
		if tt, ok := m["text"].(string); ok {
			m["text"] = tt + cc.Text
		} else {
			m["text"] = cc.Text
		}
	}
	for k, v := range r.Result.StructuredContent {
		m[k] = v
	}
	_ = os.WriteFile(c.lg.Dir()+"/mcp-"+tool+".json", []byte(resp), 0o644)
	return m, r.Result.IsError
}

func (c *mcpClient) postRaw(path, body string) (string, string) {
	headers := map[string]string{
		"Content-Type":   "application/json",
		"Accept":         "application/json, text/event-stream",
		"X-Agent-ID":     c.agentID,
		"Authorization":  "Bearer " + c.envelope,
		"Mcp-Session-Id": c.sessID,
	}
	return c.curl(nil, "POST", "http://sms:8080"+path, headers, body, "/tmp/curl-hdr.txt")
}

func (c *mcpClient) curlRaw(path, body string) (string, string) {
	return c.postRaw(path, body)
}

func dechunk(s string) string {
	s = strings.TrimSpace(s)
	if !strings.Contains(s, "\r\n") && !strings.Contains(s, "\n") {
		return s
	}
	var b strings.Builder
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line == "0" {
			continue
		}
		if _, err := fmt.Sscanf(line, "%x", new(int)); err == nil && len(line) <= 4 {
			continue
		}
		b.WriteString(line)
	}
	out := b.String()
	if strings.HasPrefix(strings.TrimSpace(out), "{") {
		return out
	}
	return s
}
