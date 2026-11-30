package web

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/Leevan-Zhang/ssh_mcp/internal/store"
)

func grantFixture(t *testing.T) (*Handler, string) {
	t.Helper()
	h, st := testHandler(t)
	id, _, _, err := st.RegisterAgent("claude-mac")
	if err != nil {
		t.Fatal(err)
	}
	for _, alias := range []string{"s1", "s2"} {
		if err := st.CreateServer(alias, alias+".example.com", 22, "root", "key", "secret"); err != nil {
			t.Fatal(err)
		}
	}
	return h, id
}

func renderGrantPage(t *testing.T, h *Handler, sess *http.Cookie, id string) string {
	t.Helper()
	req := httptest.NewRequest("GET", "/ui/agents?grant="+id, nil)
	req.AddCookie(sess)
	rec := httptest.NewRecorder()
	h.agents(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("grant page failed: %d", rec.Code)
	}
	return rec.Body.String()
}

func redirectMsg(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("want redirect, got %d", rec.Code)
	}
	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatalf("bad location header: %v", err)
	}
	return loc.Query().Get("msg")
}

func TestGrantPagePrefillsCurrentPermissions(t *testing.T) {
	h, id := grantFixture(t)
	sess, _ := loginCookies(t, h)
	if err := h.st.SetGrant(id, "s1", true, false); err != nil {
		t.Fatal(err)
	}
	body := renderGrantPage(t, h, sess, id)
	if !strings.Contains(body, `name="exec-s1" checked`) {
		t.Fatal("exec checkbox for granted server should be checked")
	}
	if strings.Contains(body, `name="sftp-s1" checked`) {
		t.Fatal("sftp checkbox must stay unchecked when not granted")
	}
	if strings.Contains(body, `name="exec-s2" checked`) || strings.Contains(body, `name="sftp-s2" checked`) {
		t.Fatal("ungranted server must render unchecked")
	}
	if !strings.Contains(body, "claude-mac") {
		t.Fatal("grant page should show the agent name")
	}
}

func TestGrantSaveAppliesMatrix(t *testing.T) {
	h, id := grantFixture(t)
	sess, csrf := loginCookies(t, h)

	rec, req := authedPost("/ui/grants", sess, csrf, url.Values{
		"op":       {"save"},
		"agent_id": {id},
		"servers":  {"s1", "s2"},
		"exec-s1":  {"on"},
		"sftp-s1":  {"on"},
		"exec-s2":  {"on"},
	})
	h.grants(rec, req)
	if msg := redirectMsg(t, rec); !strings.Contains(msg, "已保存授权") {
		t.Fatalf("unexpected redirect message: %q", msg)
	}
	grants, _ := h.st.ListGrants()
	if len(grants) != 2 {
		t.Fatalf("want 2 grants, got %d", len(grants))
	}
	byAlias := map[string]store.Grant{}
	for _, g := range grants {
		byAlias[g.ServerAlias] = g
	}
	if s1 := byAlias["s1"]; !s1.AllowExec || !s1.AllowSFTP {
		t.Fatalf("s1 should allow exec+sftp, got %+v", s1)
	}
	if s2 := byAlias["s2"]; !s2.AllowExec || s2.AllowSFTP {
		t.Fatalf("s2 should allow exec only, got %+v", s2)
	}

	rec2, req2 := authedPost("/ui/grants", sess, csrf, url.Values{
		"op":       {"save"},
		"agent_id": {id},
		"servers":  {"s1", "s2"},
		"exec-s2":  {"on"},
	})
	h.grants(rec2, req2)
	grants2, _ := h.st.ListGrants()
	if len(grants2) != 1 || grants2[0].ServerAlias != "s2" {
		t.Fatalf("clearing both boxes must revoke s1, got %+v", grants2)
	}
	if grants2[0].AllowSFTP {
		t.Fatal("s2 sftp should stay revoked")
	}
}

func TestGrantSaveRejectsUnknownAgent(t *testing.T) {
	h, _ := grantFixture(t)
	sess, csrf := loginCookies(t, h)
	rec, req := authedPost("/ui/grants", sess, csrf, url.Values{
		"op":       {"save"},
		"agent_id": {"no-such-agent"},
		"servers":  {"s1"},
		"exec-s1":  {"on"},
	})
	h.grants(rec, req)
	if msg := redirectMsg(t, rec); !strings.Contains(msg, "保存失败") {
		t.Fatalf("unexpected redirect message: %q", msg)
	}
	if grants, _ := h.st.ListGrants(); len(grants) != 0 {
		t.Fatalf("unknown agent must not create grants, got %+v", grants)
	}
}

func TestGrantPageUnknownAgentRedirects(t *testing.T) {
	h, _ := grantFixture(t)
	sess, _ := loginCookies(t, h)
	req := httptest.NewRequest("GET", "/ui/agents?grant=missing", nil)
	req.AddCookie(sess)
	rec := httptest.NewRecorder()
	h.agents(rec, req)
	loc, err := url.Parse(rec.Header().Get("Location"))
	if rec.Code != http.StatusSeeOther || err != nil || loc.Path != "/ui/agents" || !strings.Contains(loc.Query().Get("msg"), "不存在") {
		t.Fatalf("unknown agent should redirect back with a message, got %d %q", rec.Code, rec.Header().Get("Location"))
	}
}

func TestAgentsGrantTableShowsAgentName(t *testing.T) {
	h, id := grantFixture(t)
	sess, _ := loginCookies(t, h)
	if err := h.st.SetGrant(id, "s1", true, true); err != nil {
		t.Fatal(err)
	}
	body := renderAgents(t, h, sess)
	if !strings.Contains(body, "claude-mac") {
		t.Fatal("grants table should show the agent name instead of a bare UUID")
	}
	if !strings.Contains(body, `name="server" value="s1"`) {
		t.Fatal("grants table must keep the remove form intact")
	}
}

func TestGrantDelRemovesRow(t *testing.T) {
	h, id := grantFixture(t)
	sess, csrf := loginCookies(t, h)
	if err := h.st.SetGrant(id, "s1", true, true); err != nil {
		t.Fatal(err)
	}
	rec, req := authedPost("/ui/grants", sess, csrf, url.Values{"op": {"del"}, "agent_id": {id}, "server": {"s1"}})
	h.grants(rec, req)
	if msg := redirectMsg(t, rec); !strings.Contains(msg, "已移除授权") {
		t.Fatalf("unexpected redirect message: %q", msg)
	}
	if grants, _ := h.st.ListGrants(); len(grants) != 0 {
		t.Fatalf("grant should be removed, got %+v", grants)
	}
}
