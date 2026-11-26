package e2e

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Leevan-Zhang/ssh_mcp/test/e2e/internal/logx"
	"github.com/Leevan-Zhang/ssh_mcp/test/e2e/internal/netx"
)

var testImage = envOr("E2E_SMS_IMAGE", "")

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func setupEnv(t *testing.T, lg *logx.Logger, image string) *netx.Env {
	t.Helper()
	os.Setenv("E2E_KEEP", "1")
	env, err := netx.Setup(image)
	if err != nil {
		t.Fatalf("setup env: %v", err)
	}
	t.Cleanup(func() {
		env.DumpLogs(lg.Dir())
		env.Teardown()
	})
	lg.Log("net=%s vol=%s sms=%s sshd=%s image=%s", env.Network, env.Volume, env.SMSName, env.SSHDName, image)
	if err := env.Ready(60 * time.Second); err != nil {
		t.Fatalf("sms not ready: %v", err)
	}
	return env
}

func execOK(t *testing.T, env *netx.Env, container string, args ...string) string {
	t.Helper()
	out, err := env.Exec(container, args...)
	if err != nil {
		t.Fatalf("exec %s %v: %v: %s", container, args, err, out)
	}
	return out
}

func execMayFail(env *netx.Env, container string, args ...string) (string, error) {
	return env.Exec(container, args...)
}

func mcpCall(t *testing.T, env *netx.Env, lg *logx.Logger, agentID, envelope, tool string, args map[string]any) map[string]any {
	t.Helper()
	t.Logf("mcpCall via newMCP path (legacy stub, should not be used)")
	return map[string]any{}
}

func mcpCallRaw(env *netx.Env, lg *logx.Logger, agentID, envelope, tool string, args map[string]any) (bool, string) {
	payload := map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": tool, "arguments": args},
	}
	raw, _ := json.Marshal(payload)
	quoted := strings.ReplaceAll(string(raw), `'`, `'\''`)
	out, _ := env.Exec(env.SMSName, "sh", "-c",
		"wget -qO- --header='Content-Type: application/json' --header='X-Agent-ID: "+agentID+
			"' --header='Authorization: Bearer "+envelope+"' --post-data='"+quoted+"' http://localhost:8080/mcp/")
	lg.Log("MCP(raw) %s resp=%.500s", tool, out)
	return strings.Contains(out, `"isError":true`) || strings.Contains(out, "401"), out
}
