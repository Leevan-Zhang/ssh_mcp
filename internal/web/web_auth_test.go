package web

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Leevan-Zhang/ssh_mcp/internal/sshmux"
	"github.com/Leevan-Zhang/ssh_mcp/internal/store"
)

func testHandler(t *testing.T) (*Handler, *store.Store) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("SMS_MASTER_KEY", "")
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if err := st.SetAdminPassword("long-test-password-1"); err != nil {
		t.Fatal(err)
	}
	m := sshmux.New(st)
	t.Cleanup(func() { m.Close() })
	h := New(st, m, "http://localhost:8080")
	t.Cleanup(func() { h.Close() })
	return h, st
}

func loginCookies(t *testing.T, h *Handler) (*http.Cookie, string) {
	t.Helper()
	form := url.Values{"password": {"long-test-password-1"}}
	req := httptest.NewRequest("POST", "/ui/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	h.login(rec, req)
	res := rec.Result()
	defer res.Body.Close()
	var sess *http.Cookie
	for _, c := range res.Cookies() {
		if c.Name == "sms_admin" {
			sess = c
		}
	}
	if sess == nil {
		t.Fatal("no session cookie")
	}
	h.mu.Lock()
	csrf := h.sess[sess.Value].csrf
	h.mu.Unlock()
	if csrf == "" {
		t.Fatal("no csrf stored")
	}
	return sess, csrf
}

func authedPost(path string, sess *http.Cookie, csrf string, form url.Values) (*httptest.ResponseRecorder, *http.Request) {
	if form == nil {
		form = url.Values{}
	}
	form.Set("csrf", csrf)
	req := httptest.NewRequest("POST", path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(sess)
	return httptest.NewRecorder(), req
}

func TestNeedSetupFailClosed(t *testing.T) {
	h, st := testHandler(t)
	st.Close()
	if _, err := h.needSetup(); err == nil {
		t.Fatal("db error should fail closed")
	}
	req := httptest.NewRequest("GET", "/ui/", nil)
	rec := httptest.NewRecorder()
	h.requireAuth(func(w http.ResponseWriter, r *http.Request) {})(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("want 503, got %d", rec.Code)
	}
}

func TestLoginRateLimit(t *testing.T) {
	h, _ := testHandler(t)
	form := url.Values{"password": {"wrong"}}
	for i := 0; i < 5; i++ {
		req := httptest.NewRequest("POST", "/ui/login", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.RemoteAddr = "9.9.9.9:1"
		h.login(httptest.NewRecorder(), req)
	}
	req := httptest.NewRequest("POST", "/ui/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.RemoteAddr = "9.9.9.9:1"
	rec := httptest.NewRecorder()
	h.login(rec, req)
	if !strings.Contains(rec.Body.String(), "稍后再试") {
		t.Fatal("expected rate limit message")
	}
}

func TestCSRFServersReject(t *testing.T) {
	h, _ := testHandler(t)
	sess, _ := loginCookies(t, h)
	req := httptest.NewRequest("POST", "/ui/servers", strings.NewReader(url.Values{"op": {"del"}, "alias": {"x"}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(sess)
	rec := httptest.NewRecorder()
	h.servers(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("missing csrf should 403, got %d", rec.Code)
	}
}

func TestServersDelAndGrantsCleanup(t *testing.T) {
	h, st := testHandler(t)
	sess, csrf := loginCookies(t, h)
	if err := st.CreateServer("s1", "h", 22, "u", "password", "p"); err != nil {
		t.Fatal(err)
	}
	id, _, _, _ := st.RegisterAgent("a1")
	if err := st.SetGrant(id, "s1", true, true); err != nil {
		t.Fatal(err)
	}
	rec, req := authedPost("/ui/servers", sess, csrf, url.Values{"op": {"del"}, "alias": {"s1"}})
	h.servers(rec, req)
	if st.HasServer("s1") {
		t.Fatal("server should be deleted")
	}
	if err := st.CheckGrant(id, "s1", false); err == nil {
		t.Fatal("grants should be cleaned")
	}
}

func TestExportRequiresPostAndLongPassword(t *testing.T) {
	h, st := testHandler(t)
	sess, csrf := loginCookies(t, h)
	req := httptest.NewRequest("GET", "/api/v1/backup/export", nil)
	req.AddCookie(sess)
	rec := httptest.NewRecorder()
	h.backupExport(rec, req)
	if rec.Code != http.StatusSeeOther && rec.Code != http.StatusMethodNotAllowed && rec.Code != http.StatusForbidden {
		t.Fatalf("GET export should not succeed, got %d", rec.Code)
	}
	if err := st.CreateServer("s9", "h", 22, "u", "password", "p"); err != nil {
		t.Fatal(err)
	}
	rec2, req2 := authedPost("/api/v1/backup/export", sess, csrf, url.Values{"password": {"short"}})
	h.backupExport(rec2, req2)
	if rec2.Code != http.StatusBadRequest {
		t.Fatalf("short password should 400, got %d", rec2.Code)
	}
}

func TestServersEditPrefillsForm(t *testing.T) {
	h, st := testHandler(t)
	sess, _ := loginCookies(t, h)
	if err := st.CreateServer("s1", "old-host", 2200, "old-user", "key", "PRIVATE-KEY-BODY"); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "/ui/servers?edit=s1", nil)
	req.AddCookie(sess)
	rec := httptest.NewRecorder()
	h.servers(rec, req)
	body := rec.Body.String()
	for _, want := range []string{`value="old-host"`, `value="2200"`, `value="old-user"`, "保存修改", `readonly`} {
		if !strings.Contains(body, want) {
			t.Fatalf("edit form missing %q", want)
		}
	}
	if strings.Contains(body, "PRIVATE-KEY-BODY") {
		t.Fatal("secret must never be rendered back to the browser")
	}
}

func TestServersUpdateKeepsSecretWhenBlank(t *testing.T) {
	h, st := testHandler(t)
	sess, csrf := loginCookies(t, h)
	if err := st.CreateServer("s1", "h1", 22, "u1", "password", "old-secret"); err != nil {
		t.Fatal(err)
	}
	rec, req := authedPost("/ui/servers", sess, csrf, url.Values{
		"op": {"update"}, "alias": {"s1"}, "host": {"h2"}, "port": {"2222"},
		"username": {"u2"}, "auth_type": {"password"}, "secret": {""},
	})
	h.servers(rec, req)
	sv, err := st.GetServer("s1")
	if err != nil {
		t.Fatal(err)
	}
	if sv.Host != "h2" || sv.Port != 2222 || sv.Username != "u2" {
		t.Fatalf("fields not updated: %+v", sv.Server)
	}
	if sv.Secret != "old-secret" {
		t.Fatalf("blank secret should keep old one, got %q", sv.Secret)
	}
}

func TestServersUpdateReplacesSecret(t *testing.T) {
	h, st := testHandler(t)
	sess, csrf := loginCookies(t, h)
	if err := st.CreateServer("s1", "h1", 22, "u1", "password", "old-secret"); err != nil {
		t.Fatal(err)
	}
	rec, req := authedPost("/ui/servers", sess, csrf, url.Values{
		"op": {"update"}, "alias": {"s1"}, "host": {"h1"}, "port": {"22"},
		"username": {"u1"}, "auth_type": {"key"}, "secret": {"NEW-KEY"},
	})
	h.servers(rec, req)
	sv, err := st.GetServer("s1")
	if err != nil {
		t.Fatal(err)
	}
	if sv.Secret != "NEW-KEY" || sv.AuthType != "key" {
		t.Fatalf("secret not replaced: %+v", sv.Server)
	}
}

func TestServersCreateDuplicateAliasRejected(t *testing.T) {
	h, st := testHandler(t)
	sess, csrf := loginCookies(t, h)
	if err := st.CreateServer("s1", "h1", 22, "u1", "password", "p1"); err != nil {
		t.Fatal(err)
	}
	rec, req := authedPost("/ui/servers", sess, csrf, url.Values{
		"alias": {"s1"}, "host": {"hijack"}, "port": {"22"}, "username": {"u"}, "auth_type": {"password"}, "secret": {"p2"},
	})
	h.servers(rec, req)
	sv, err := st.GetServer("s1")
	if err != nil {
		t.Fatal(err)
	}
	if sv.Host != "h1" || sv.Secret != "p1" {
		t.Fatalf("duplicate alias must not silently overwrite: %+v", sv.Server)
	}
	if !strings.Contains(rec.Body.String(), "已存在") {
		t.Fatal("expected duplicate alias message")
	}
}

func TestSessionExpiryAndLogout(t *testing.T) {
	h, _ := testHandler(t)
	sess, _ := loginCookies(t, h)
	h.mu.Lock()
	h.sess[sess.Value].lastSeen = time.Now().Add(-time.Hour)
	h.mu.Unlock()
	req := httptest.NewRequest("GET", "/ui/", nil)
	req.AddCookie(sess)
	if _, ok := h.authed(req); ok {
		t.Fatal("idle session should expire")
	}
	sess2, csrf2 := loginCookies(t, h)
	rec, req2 := authedPost("/ui/logout", sess2, csrf2, nil)
	h.logout(rec, req2)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("logout should redirect, got %d", rec.Code)
	}
	foundExpired := false
	for _, c := range rec.Result().Cookies() {
		if c.Name == "sms_admin" && c.MaxAge < 0 {
			foundExpired = true
		}
	}
	if !foundExpired {
		t.Fatal("logout should clear cookie")
	}
}

func TestSecureCookieFlags(t *testing.T) {
	h, _ := testHandler(t)
	h.secureCookie = true
	c := h.authedCookie("x")
	if !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteStrictMode || c.MaxAge <= 0 {
		t.Fatalf("bad cookie flags: %+v", c)
	}
}

func TestRegisterDisabled(t *testing.T) {
	h, _ := testHandler(t)
	req := httptest.NewRequest("POST", "/api/v1/agents/register", strings.NewReader(`{"name":"x"}`))
	rec := httptest.NewRecorder()
	h.register(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("register should be disabled, got %d", rec.Code)
	}
}
