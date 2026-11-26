package mcptools

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Leevan-Zhang/ssh_mcp/internal/sshmux"
	"github.com/Leevan-Zhang/ssh_mcp/internal/store"
)

func testTools(t *testing.T) (*Tools, *store.Store) {
	t.Helper()
	t.Setenv("SMS_MASTER_KEY", "")
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	m := sshmux.New(st)
	t.Cleanup(func() { m.Close() })
	return New(st, m), st
}

func TestAuthMiddlewareRecordsLastSeen(t *testing.T) {
	tools, st := testTools(t)
	id, _, env, err := st.RegisterAgent("seen-agent")
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/mcp", nil)
	req.Header.Set("X-Agent-ID", id)
	req.Header.Set("Authorization", "Bearer "+env)
	rec := httptest.NewRecorder()
	tools.authMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("auth should pass, got %d %q", rec.Code, rec.Body.String())
	}
	got, err := st.GetAgent(id)
	if err != nil {
		t.Fatal(err)
	}
	if got.LastSeenAt == "" {
		t.Fatal("authenticated request should record last_seen_at")
	}
	if got.LastActionAt != "" {
		t.Fatal("auth alone must not count as an action")
	}
}

func TestCallToolRecordsLastAction(t *testing.T) {
	tools, st := testTools(t)
	id, _, env, err := st.RegisterAgent("act-agent")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(tools.Handler())
	defer srv.Close()
	session := ""
	call := func(body string) *http.Response {
		req, err := http.NewRequest("POST", srv.URL+"/mcp", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("X-Agent-ID", id)
		req.Header.Set("Authorization", "Bearer "+env)
		if session != "" {
			req.Header.Set("Mcp-Session-Id", session)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if s := res.Header.Get("Mcp-Session-Id"); s != "" {
			session = s
		}
		t.Cleanup(func() { res.Body.Close() })
		return res
	}
	init := call(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`)
	if init.StatusCode != http.StatusOK {
		t.Fatalf("initialize failed: %d", init.StatusCode)
	}
	got, _ := st.GetAgent(id)
	if got.LastSeenAt == "" {
		t.Fatal("initialize should record last_seen_at")
	}
	if got.LastActionAt != "" {
		t.Fatal("initialize is not an action")
	}
	res := call(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"sms_ssh_close","arguments":{"server":"nope"}}}`)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("tools/call failed: %d", res.StatusCode)
	}
	got, _ = st.GetAgent(id)
	if got.LastActionAt == "" {
		t.Fatal("tools/call should record last_action_at")
	}
}

func TestAuthMiddlewareRejectsBadEnvelope(t *testing.T) {
	tools, st := testTools(t)
	id, _, _, _ := st.RegisterAgent("bad-agent")
	req := httptest.NewRequest("POST", "/mcp", nil)
	req.Header.Set("X-Agent-ID", id)
	req.Header.Set("Authorization", "Bearer nope")
	rec := httptest.NewRecorder()
	tools.authMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})).ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad envelope should 401, got %d", rec.Code)
	}
	got, _ := st.GetAgent(id)
	if got.LastSeenAt != "" {
		t.Fatal("failed auth must not record last_seen_at")
	}
}
