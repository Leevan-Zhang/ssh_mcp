package web

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestAgentsCreateRedirectsAndShowsCredentialOnce(t *testing.T) {
	h, st := testHandler(t)
	sess, csrf := loginCookies(t, h)

	rec, req := authedPost("/ui/agents", sess, csrf, url.Values{"name": {"claude-mac"}})
	h.agents(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("create should redirect (POST-Redirect-GET), got %d", rec.Code)
	}
	list, _ := st.ListAgents()
	if len(list) != 1 {
		t.Fatalf("want 1 agent after create, got %d", len(list))
	}

	first := httptest.NewRequest("GET", "/ui/agents", nil)
	first.AddCookie(sess)
	rec1 := httptest.NewRecorder()
	h.agents(rec1, first)
	body1 := rec1.Body.String()
	if !strings.Contains(body1, "生成凭证") || !strings.Contains(body1, list[0].ID) {
		t.Fatal("first GET should render the credential card")
	}

	second := httptest.NewRequest("GET", "/ui/agents", nil)
	second.AddCookie(sess)
	rec2 := httptest.NewRecorder()
	h.agents(rec2, second)
	if strings.Contains(rec2.Body.String(), "生成凭证") {
		t.Fatal("refresh must not show the credential card again")
	}
	after, _ := st.ListAgents()
	if len(after) != 1 {
		t.Fatalf("refresh must not create agents, got %d", len(after))
	}
}

func TestAgentsCreateValidationErrorShownOnce(t *testing.T) {
	h, st := testHandler(t)
	sess, csrf := loginCookies(t, h)
	rec, req := authedPost("/ui/agents", sess, csrf, url.Values{"name": {"   "}})
	h.agents(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("invalid create should still redirect, got %d", rec.Code)
	}
	body := httptest.NewRecorder()
	get := httptest.NewRequest("GET", "/ui/agents", nil)
	get.AddCookie(sess)
	h.agents(body, get)
	if !strings.Contains(body.Body.String(), "创建失败") {
		t.Fatal("expected validation error to be surfaced once")
	}
	if list, _ := st.ListAgents(); len(list) != 0 {
		t.Fatalf("invalid name must not create an agent, got %d", len(list))
	}
}

func TestAgentDownloadServesPendingEnvelope(t *testing.T) {
	h, _ := testHandler(t)
	sess, csrf := loginCookies(t, h)
	rec, req := authedPost("/ui/agents", sess, csrf, url.Values{"name": {"dl"}})
	h.agents(rec, req)
	list, _ := h.st.ListAgents()
	id := list[0].ID

	dl := httptest.NewRequest("GET", "/ui/agents?download="+id, nil)
	dl.AddCookie(sess)
	dlRec := httptest.NewRecorder()
	h.agents(dlRec, dl)
	if dlRec.Code != http.StatusOK || !strings.Contains(dlRec.Body.String(), "envelope") {
		t.Fatalf("download should serve the pending envelope, got %d %q", dlRec.Code, dlRec.Body.String())
	}
	if cd := dlRec.Header().Get("Content-Disposition"); !strings.Contains(cd, "agent-"+id+".json") {
		t.Fatalf("bad content-disposition: %q", cd)
	}
}

func TestAgentDownloadExpiresAfterPageRenderedAgain(t *testing.T) {
	h, _ := testHandler(t)
	sess, csrf := loginCookies(t, h)
	rec, req := authedPost("/ui/agents", sess, csrf, url.Values{"name": {"dl"}})
	h.agents(rec, req)
	list, _ := h.st.ListAgents()
	id := list[0].ID

	renderAgents(t, h, sess)
	renderAgents(t, h, sess)

	dl := httptest.NewRequest("GET", "/ui/agents?download="+id, nil)
	dl.AddCookie(sess)
	staleRec := httptest.NewRecorder()
	h.agents(staleRec, dl)
	if staleRec.Code != http.StatusGone {
		t.Fatalf("envelope is one-shot, later download should 410, got %d", staleRec.Code)
	}
}

func TestAgentListShowsConnectionState(t *testing.T) {
	h, st := testHandler(t)
	sess, _ := loginCookies(t, h)
	id, _, _, err := st.RegisterAgent("online-one")
	if err != nil {
		t.Fatal(err)
	}
	st.TouchAgentSeen(id)
	st.TouchAgentAction(id)
	got := renderAgents(t, h, sess)
	for _, want := range []string{"MCP 连接", "已连接", "最近连接", "最近动作"} {
		if !strings.Contains(got, want) {
			t.Fatalf("agent list missing %q", want)
		}
	}
	if strings.Contains(got, "未连接") {
		t.Fatal("freshly seen agent should not render as 未连接")
	}
}

func TestAgentListMarksStaleAgentOffline(t *testing.T) {
	h, st := testHandler(t)
	sess, _ := loginCookies(t, h)
	id, _, _, _ := st.RegisterAgent("stale-one")
	st.TouchAgentSeen(id)

	defer func(d time.Duration) { onlineWindow = d }(onlineWindow)
	onlineWindow = -time.Second
	got := renderAgents(t, h, sess)
	if !strings.Contains(got, "未连接") {
		t.Fatal("agent outside the liveness window should render as 未连接")
	}
	if strings.Contains(got, "已连接") {
		t.Fatal("stale agent must not render as 已连接")
	}
}

func TestAgentListNeverSeenShowsDash(t *testing.T) {
	h, st := testHandler(t)
	sess, _ := loginCookies(t, h)
	if _, _, _, err := st.RegisterAgent("never-seen"); err != nil {
		t.Fatal(err)
	}
	got := renderAgents(t, h, sess)
	if !strings.Contains(got, "—") {
		t.Fatal("agent that never connected should render a dash for timestamps")
	}
}

func TestDisabledAgentShowsUnavailable(t *testing.T) {
	h, st := testHandler(t)
	sess, _ := loginCookies(t, h)
	id, _, _, _ := st.RegisterAgent("off-one")
	if err := st.SetAgentStatus(id, "disabled"); err != nil {
		t.Fatal(err)
	}
	got := renderAgents(t, h, sess)
	if !strings.Contains(got, "不可用") {
		t.Fatal("disabled agent should render as 不可用")
	}
}

func renderAgents(t *testing.T, h *Handler, sess *http.Cookie) string {
	t.Helper()
	req := httptest.NewRequest("GET", "/ui/agents", nil)
	req.AddCookie(sess)
	rec := httptest.NewRecorder()
	h.agents(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("agents page failed: %d", rec.Code)
	}
	return rec.Body.String()
}
