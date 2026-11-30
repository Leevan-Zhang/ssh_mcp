package web

import (
	"embed"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Leevan-Zhang/ssh_mcp/internal/sshmux"
	"github.com/Leevan-Zhang/ssh_mcp/internal/store"
)

//go:embed all:templates all:static
var assets embed.FS

func mustSub(fsys embed.FS, dir string) fs.FS {
	sub, err := fs.Sub(fsys, dir)
	if err != nil {
		panic(err)
	}
	return sub
}

const (
	sessionTTL      = 12 * time.Hour
	sessionIdleTTL  = 30 * time.Minute
	csrfTokenLength = 32
)

type sessionEntry struct {
	csrf     string
	created  time.Time
	lastSeen time.Time
	flash    *agentFlash
}

// agentFlash is a one-shot credential card shown right after an agent is
// created. It lives in the admin session so a refresh cannot replay the POST
// and mint a new agent; the next render after the first drops it for good.
type agentFlash struct {
	Name       string
	ID         string
	Credential string
	Err        string
	Shown      bool
}

type AgentRow struct {
	store.Agent
	Online     bool
	SeenText   string
	ActionText string
}

// GrantRow decorates a stored grant with the owning agent's name so the
// grants table never renders a naked UUID.
type GrantRow struct {
	store.Grant
	AgentName   string
	AgentStatus string
}

// onlineWindow is how recently an agent must have called the MCP endpoint to
// count as connected. Streamable HTTP clients are request/response only, so a
// session id alone says nothing about liveness.
var onlineWindow = 2 * time.Minute

type Handler struct {
	st           *store.Store
	mux          *sshmux.Mux
	tpl          map[string]*template.Template
	sess         map[string]*sessionEntry
	mu           sync.Mutex
	base         string
	secureCookie bool
	trustProxy   bool
	stopCh       chan struct{}
}

func New(st *store.Store, mux *sshmux.Mux, base string) *Handler {
	h := &Handler{st: st, mux: mux, tpl: map[string]*template.Template{}, sess: map[string]*sessionEntry{}, base: base, stopCh: make(chan struct{})}
	for _, p := range []string{"overview", "servers", "agents", "grant", "sessions", "backup"} {
		h.tpl[p] = template.Must(template.ParseFS(assets, "templates/layout.html", "templates/"+p+".html"))
	}
	h.tpl["setup"] = template.Must(template.ParseFS(assets, "templates/setup.html"))
	h.tpl["login"] = template.Must(template.ParseFS(assets, "templates/login.html"))
	go h.sessionReaper()
	return h
}

func (h *Handler) Close() {
	select {
	case <-h.stopCh:
	default:
		close(h.stopCh)
	}
}

func (h *Handler) sessionReaper() {
	t := time.NewTicker(5 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-h.stopCh:
			return
		case <-t.C:
			now := time.Now()
			h.mu.Lock()
			for tok, e := range h.sess {
				if now.Sub(e.created) > sessionTTL || now.Sub(e.lastSeen) > sessionIdleTTL {
					delete(h.sess, tok)
				}
			}
			h.mu.Unlock()
		}
	}
}

func (h *Handler) authed(r *http.Request) (string, bool) {
	c, err := r.Cookie("sms_admin")
	if err != nil {
		return "", false
	}
	now := time.Now()
	h.mu.Lock()
	defer h.mu.Unlock()
	e, ok := h.sess[c.Value]
	if !ok {
		return "", false
	}
	if now.Sub(e.created) > sessionTTL || now.Sub(e.lastSeen) > sessionIdleTTL {
		delete(h.sess, c.Value)
		return "", false
	}
	e.lastSeen = now
	return e.csrf, true
}

func (h *Handler) checkCSRF(w http.ResponseWriter, r *http.Request) bool {
	csrf, ok := h.authed(r)
	if !ok {
		http.Redirect(w, r, "/ui/login", http.StatusSeeOther)
		return false
	}
	if r.Method != "POST" {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return false
	}
	if got := r.FormValue("csrf"); got == "" || got != csrf {
		http.Error(w, "bad csrf token", http.StatusForbidden)
		return false
	}
	return true
}

func (h *Handler) needSetup() (bool, error) {
	ok, err := h.st.IsAdminSetup()
	if err != nil {
		return false, err
	}
	return !ok, nil
}

func (h *Handler) Routes(mux *http.ServeMux) {
	mux.Handle("/ui/static/", http.StripPrefix("/ui/static/", http.FileServer(http.FS(mustSub(assets, "static")))))
	mux.HandleFunc("/ui/setup", h.setup)
	mux.HandleFunc("/ui/login", h.login)
	mux.HandleFunc("/ui/logout", h.logout)
	mux.HandleFunc("/ui/", h.requireAuth(h.overview))
	mux.HandleFunc("/ui/servers", h.requireAuth(h.servers))
	mux.HandleFunc("/ui/agents", h.requireAuth(h.agents))
	mux.HandleFunc("/ui/grants", h.requireAuth(h.grants))
	mux.HandleFunc("/ui/sessions", h.requireAuth(h.sessions))
	mux.HandleFunc("/ui/backup", h.requireAuth(h.backupPage))
	mux.HandleFunc("/ui/backup/import", h.requireAuth(h.backupImport))
	mux.HandleFunc("/api/v1/agents/register", h.register)
	mux.HandleFunc("/api/v1/backup/export", h.requireAuth(h.backupExport))
}

func (h *Handler) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		need, err := h.needSetup()
		if err != nil {
			http.Error(w, "setup state unavailable", http.StatusServiceUnavailable)
			return
		}
		if need {
			http.Redirect(w, r, "/ui/setup", http.StatusSeeOther)
			return
		}
		if _, ok := h.authed(r); !ok {
			http.Redirect(w, r, "/ui/login", http.StatusSeeOther)
			return
		}
		next(w, r)
	}
}

func (h *Handler) setup(w http.ResponseWriter, r *http.Request) {
	need, err := h.needSetup()
	if err != nil {
		http.Error(w, "setup state unavailable", http.StatusServiceUnavailable)
		return
	}
	if !need {
		http.Redirect(w, r, "/ui/login", http.StatusSeeOther)
		return
	}
	if r.Method == "POST" {
		if err := h.st.SetAdminPassword(r.FormValue("password")); err != nil {
			h.tpl["setup"].ExecuteTemplate(w, "content", map[string]any{"Err": err.Error()})
			return
		}
		h.loginOK(w, r)
		return
	}
	h.tpl["setup"].ExecuteTemplate(w, "content", nil)
}

func (h *Handler) login(w http.ResponseWriter, r *http.Request) {
	need, err := h.needSetup()
	if err != nil {
		http.Error(w, "setup state unavailable", http.StatusServiceUnavailable)
		return
	}
	if need {
		http.Redirect(w, r, "/ui/setup", http.StatusSeeOther)
		return
	}
	if r.Method == "POST" {
		ip := h.clientIP(r)
		if !loginLimiter.allow(ip) {
			h.tpl["login"].ExecuteTemplate(w, "content", map[string]any{"Err": "尝试过多，请稍后再试"})
			return
		}
		if err := h.st.CheckAdminPassword(r.FormValue("password")); err != nil {
			h.tpl["login"].ExecuteTemplate(w, "content", map[string]any{"Err": "密码错误"})
			return
		}
		loginLimiter.reset(ip)
		h.loginOK(w, r)
		return
	}
	h.tpl["login"].ExecuteTemplate(w, "content", nil)
}

func (h *Handler) authedCookie(value string) *http.Cookie {
	return &http.Cookie{
		Name:     "sms_admin",
		Value:    value,
		Path:     "/",
		HttpOnly: true,
		Secure:   h.secureCookie,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   int(sessionTTL / time.Second),
	}
}

func (h *Handler) loginOK(w http.ResponseWriter, r *http.Request) {
	tok := randToken()
	csrf := randToken()
	now := time.Now()
	h.mu.Lock()
	h.sess[tok] = &sessionEntry{csrf: csrf, created: now, lastSeen: now}
	h.mu.Unlock()
	http.SetCookie(w, h.authedCookie(tok))
	http.Redirect(w, r, "/ui/", http.StatusSeeOther)
}

func (h *Handler) logout(w http.ResponseWriter, r *http.Request) {
	if r.Method == "POST" {
		if !h.checkCSRF(w, r) {
			return
		}
		if c, err := r.Cookie("sms_admin"); err == nil {
			h.mu.Lock()
			delete(h.sess, c.Value)
			h.mu.Unlock()
		}
		c := h.authedCookie("")
		c.MaxAge = -1
		http.SetCookie(w, c)
		http.Redirect(w, r, "/ui/login", http.StatusSeeOther)
		return
	}
	csrf, ok := h.authed(r)
	if !ok {
		http.Redirect(w, r, "/ui/login", http.StatusSeeOther)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprintf(w, `<form method="post" action="/ui/logout"><input type="hidden" name="csrf" value="%s"><button type="submit">退出登录</button></form>`, csrf)
}

func (h *Handler) overview(w http.ResponseWriter, r *http.Request) {
	csrf, _ := h.authed(r)
	agents, _ := h.st.ListAgents()
	servers, _ := h.st.ListServers()
	audit, _ := h.st.ListAudit(1000, 0)
	today := 0
	for _, e := range audit {
		if len(e.CreatedAt) >= 10 && strings.HasPrefix(e.CreatedAt, todayStr()) {
			today++
		}
	}
	h.tpl["overview"].ExecuteTemplate(w, "layout", map[string]any{
		"Title": "概览", "Active": "overview", "BaseURL": h.base, "CSRF": csrf,
		"Stats": map[string]any{"Agents": len(agents), "Servers": len(servers), "Sessions": len(h.mux.ListSessions()), "TodayCmds": today},
	})
}

func (h *Handler) servers(w http.ResponseWriter, r *http.Request) {
	msg, test := "", ""
	csrf, _ := h.authed(r)
	if r.Method == "POST" {
		if !h.checkCSRF(w, r) {
			return
		}
		switch r.FormValue("op") {
		case "del":
			_ = h.st.DeleteServer(r.FormValue("alias"))
			http.Redirect(w, r, "/ui/servers", http.StatusSeeOther)
			return
		case "test":
			alias := r.FormValue("alias")
			sv, err := h.st.GetServer(alias)
			if err != nil {
				test = "读取失败：" + err.Error()
			} else if out := h.mux.Exec("__admin_test__", alias, "echo SMS_OK", 10e9, 0); out.Status == "success" {
				test = alias + " 连接成功：" + strings.TrimSpace(out.Output)
				_ = sv
			} else {
				test = alias + " 连接失败：" + out.Output
			}
		case "update":
			alias := r.FormValue("alias")
			sv, err := h.st.GetServer(alias)
			if err != nil {
				msg = "读取失败：" + err.Error()
				break
			}
			secret := r.FormValue("secret")
			if secret == "" {
				secret = sv.Secret
			}
			if err := h.st.UpdateServer(alias, r.FormValue("host"), formPort(r), r.FormValue("username"), r.FormValue("auth_type"), secret); err != nil {
				msg = "保存失败：" + err.Error()
				break
			}
			h.mux.CloseServerSessions(alias)
			msg = "已更新 " + alias
		default:
			alias := r.FormValue("alias")
			if h.st.HasServer(alias) {
				msg = "别名 " + alias + " 已存在，请在列表中点击编辑"
				break
			}
			if err := h.st.CreateServer(alias, r.FormValue("host"), formPort(r), r.FormValue("username"), r.FormValue("auth_type"), r.FormValue("secret")); err != nil {
				msg = "保存失败：" + err.Error()
			} else {
				msg = "已保存 " + alias
			}
		}
	}
	var edit *store.Server
	if editAlias := r.URL.Query().Get("edit"); editAlias != "" {
		if sv, err := h.st.GetServer(editAlias); err != nil {
			if msg == "" {
				msg = "读取服务器失败：" + err.Error()
			}
		} else {
			edit = &sv.Server
		}
	}
	list, _ := h.st.ListServers()
	h.tpl["servers"].ExecuteTemplate(w, "layout", map[string]any{"Title": "服务器", "Active": "servers", "Servers": list, "Edit": edit, "Msg": msg, "TestResult": test, "CSRF": csrf})
}

func formPort(r *http.Request) int {
	port, _ := strconv.Atoi(r.FormValue("port"))
	if port == 0 {
		port = 22
	}
	return port
}

func (h *Handler) agents(w http.ResponseWriter, r *http.Request) {
	data := map[string]any{"Title": "Agent", "Active": "agents"}
	csrf, _ := h.authed(r)
	data["CSRF"] = csrf
	if r.Method == "POST" {
		if !h.checkCSRF(w, r) {
			return
		}
		switch r.FormValue("op") {
		case "disable":
			_ = h.st.SetAgentStatus(r.FormValue("id"), "disabled")
			http.Redirect(w, r, "/ui/agents", http.StatusSeeOther)
			return
		case "enable":
			_ = h.st.SetAgentStatus(r.FormValue("id"), "active")
			http.Redirect(w, r, "/ui/agents", http.StatusSeeOther)
			return
		case "del":
			_ = h.st.DeleteAgent(r.FormValue("id"))
			http.Redirect(w, r, "/ui/agents", http.StatusSeeOther)
			return
		default:
			name := strings.TrimSpace(r.FormValue("name"))
			id, _, env, err := h.st.RegisterAgent(name)
			flash := &agentFlash{Name: name, ID: id}
			if err != nil {
				flash.Err = err.Error()
			} else {
				cred, _ := json.Marshal(map[string]string{"agent_id": id, "envelope": env, "server": h.base})
				flash.Credential = string(cred)
			}
			h.setAgentFlash(r, flash)
			http.Redirect(w, r, "/ui/agents", http.StatusSeeOther)
			return
		}
	}
	if id := r.URL.Query().Get("grant"); id != "" {
		h.grantPage(w, r, id)
		return
	}
	if id := r.URL.Query().Get("download"); id != "" {
		h.downloadAgentJSON(w, r, id)
		return
	}
	if f := h.takeAgentFlash(r); f != nil {
		data["Flash"] = f
	}
	if m := r.URL.Query().Get("msg"); m != "" {
		data["Msg"] = m
	}
	rows, err := h.agentRows()
	if err != nil {
		data["Msg"] = "读取 Agent 失败：" + err.Error()
	}
	data["Agents"] = rows
	data["Grants"] = h.grantRows(rows)
	h.tpl["agents"].ExecuteTemplate(w, "layout", data)
}

// agentRows decorates stored agents with liveness: a streamable-HTTP MCP
// client only touches the gateway when it makes a request, so "connected"
// means "authenticated within onlineWindow".
func (h *Handler) agentRows() ([]AgentRow, error) {
	list, err := h.st.ListAgents()
	if err != nil {
		return nil, err
	}
	now := time.Now()
	rows := make([]AgentRow, 0, len(list))
	for _, a := range list {
		row := AgentRow{Agent: a, SeenText: fmtTime(a.LastSeenAt), ActionText: fmtTime(a.LastActionAt)}
		if t, err := time.Parse(time.RFC3339, a.LastSeenAt); err == nil {
			row.Online = now.Sub(t) <= onlineWindow
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// grantRows decorates grants with the owning agent's name and status.
// Grants normally cannot outlive their agent (deletes cascade), but imported
// or hand-edited rows fall back to the raw id so the table stays readable.
func (h *Handler) grantRows(agents []AgentRow) []GrantRow {
	grants, _ := h.st.ListGrants()
	byID := make(map[string]store.Agent, len(agents))
	for _, a := range agents {
		byID[a.ID] = a.Agent
	}
	rows := make([]GrantRow, 0, len(grants))
	for _, g := range grants {
		row := GrantRow{Grant: g, AgentName: g.AgentID, AgentStatus: "unknown"}
		if a, ok := byID[g.AgentID]; ok {
			row.AgentName, row.AgentStatus = a.Name, a.Status
		}
		rows = append(rows, row)
	}
	return rows
}

// grantPage renders the permission matrix for one agent: every configured
// server with exec/sftp checkboxes prefilled from the current grants.
func (h *Handler) grantPage(w http.ResponseWriter, r *http.Request, agentID string) {
	a, err := h.st.GetAgent(agentID)
	if err != nil {
		http.Redirect(w, r, "/ui/agents?msg="+urlQ("Agent 不存在或已删除"), http.StatusSeeOther)
		return
	}
	servers, err := h.st.ListServers()
	if err != nil {
		http.Redirect(w, r, "/ui/agents?msg="+urlQ("读取服务器失败："+err.Error()), http.StatusSeeOther)
		return
	}
	grants, err := h.st.ListGrants()
	if err != nil {
		http.Redirect(w, r, "/ui/agents?msg="+urlQ("读取授权失败："+err.Error()), http.StatusSeeOther)
		return
	}
	grantMap := map[string]store.Grant{}
	for _, g := range grants {
		if g.AgentID == agentID {
			grantMap[g.ServerAlias] = g
		}
	}
	csrf, _ := h.authed(r)
	h.tpl["grant"].ExecuteTemplate(w, "layout", map[string]any{
		"Title": "授权管理", "Active": "agents", "Agent": *a, "Servers": servers,
		"GrantMap": grantMap, "CSRF": csrf, "Msg": r.URL.Query().Get("msg"),
	})
}

func (h *Handler) downloadAgentJSON(w http.ResponseWriter, r *http.Request, id string) {
	f := h.agentFlash(r)
	if f == nil || f.ID != id || f.Credential == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusGone)
		_, _ = w.Write([]byte(`{"error":"envelope is no longer available; create a new agent to issue fresh credentials"}`))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": "agent-" + id + ".json"}))
	_, _ = w.Write([]byte(f.Credential))
}

// setAgentFlash stores the one-shot credential card on the admin session so
// the following redirect can render it exactly once.
func (h *Handler) setAgentFlash(r *http.Request, f *agentFlash) {
	c, err := r.Cookie("sms_admin")
	if err != nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if e, ok := h.sess[c.Value]; ok {
		e.flash = f
	}
}

func (h *Handler) agentFlash(r *http.Request) *agentFlash {
	c, err := r.Cookie("sms_admin")
	if err != nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if e, ok := h.sess[c.Value]; ok {
		return e.flash
	}
	return nil
}

// takeAgentFlash returns the flash to render. The first call marks it as shown
// and keeps it so the download link on that same page still works; the next
// call drops it, so a refresh never re-renders the credential.
func (h *Handler) takeAgentFlash(r *http.Request) *agentFlash {
	c, err := r.Cookie("sms_admin")
	if err != nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	e, ok := h.sess[c.Value]
	if !ok || e.flash == nil {
		return nil
	}
	if e.flash.Shown {
		e.flash = nil
		return nil
	}
	e.flash.Shown = true
	return e.flash
}

func (h *Handler) grants(w http.ResponseWriter, r *http.Request) {
	if !h.checkCSRF(w, r) {
		return
	}
	switch r.FormValue("op") {
	case "del":
		if err := h.st.DeleteGrant(r.FormValue("agent_id"), r.FormValue("server")); err != nil {
			http.Redirect(w, r, "/ui/agents?msg="+urlQ("移除授权失败："+err.Error()), http.StatusSeeOther)
			return
		}
		http.Redirect(w, r, "/ui/agents?msg="+urlQ("已移除授权"), http.StatusSeeOther)
	case "save":
		h.saveGrants(w, r)
	default:
		http.Redirect(w, r, "/ui/agents?msg="+urlQ("未知操作"), http.StatusSeeOther)
	}
}

// saveGrants applies the full desired matrix from the grant page: a checked
// box grants the operation, a row with both boxes cleared revokes that
// server's grant.
func (h *Handler) saveGrants(w http.ResponseWriter, r *http.Request) {
	agentID := r.FormValue("agent_id")
	if _, err := h.st.GetAgent(agentID); err != nil {
		http.Redirect(w, r, "/ui/agents?msg="+urlQ("保存失败：Agent 不存在或已删除"), http.StatusSeeOther)
		return
	}
	aliases := r.Form["servers"]
	if len(aliases) == 0 {
		http.Redirect(w, r, "/ui/agents?msg="+urlQ("保存失败：请求中没有服务器列表"), http.StatusSeeOther)
		return
	}
	var fails []string
	for _, alias := range aliases {
		ex := r.FormValue("exec-"+alias) == "on"
		sf := r.FormValue("sftp-"+alias) == "on"
		var err error
		switch {
		case ex && sf:
			err = h.st.SetGrant(agentID, alias, true, true)
		case ex:
			err = h.st.SetGrant(agentID, alias, true, false)
		case sf:
			err = h.st.SetGrant(agentID, alias, false, true)
		default:
			err = h.st.DeleteGrant(agentID, alias)
		}
		if err != nil {
			fails = append(fails, alias+"："+err.Error())
		}
	}
	back := "/ui/agents?grant=" + urlQ(agentID) + "&msg="
	if len(fails) > 0 {
		http.Redirect(w, r, back+urlQ("部分保存失败："+strings.Join(fails, "；")), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, back+urlQ("已保存授权"), http.StatusSeeOther)
}

func (h *Handler) sessions(w http.ResponseWriter, r *http.Request) {
	csrf, _ := h.authed(r)
	if r.Method == "POST" {
		if !h.checkCSRF(w, r) {
			return
		}
		h.mux.CloseSession(r.FormValue("agent_id"), r.FormValue("server"))
		http.Redirect(w, r, "/ui/sessions", http.StatusSeeOther)
		return
	}
	audit, _ := h.st.ListAudit(100, 0)
	h.tpl["sessions"].ExecuteTemplate(w, "layout", map[string]any{"Title": "会话与审计", "Active": "sessions", "Sessions": h.mux.ListSessions(), "Audit": audit, "CSRF": csrf})
}

func (h *Handler) backupPage(w http.ResponseWriter, r *http.Request) {
	csrf, _ := h.authed(r)
	h.tpl["backup"].ExecuteTemplate(w, "layout", map[string]any{"Title": "导入导出", "Active": "backup", "Msg": r.URL.Query().Get("msg"), "CSRF": csrf})
}

func (h *Handler) backupExport(w http.ResponseWriter, r *http.Request) {
	if !h.checkCSRF(w, r) {
		return
	}
	pw := r.PostFormValue("password")
	b, err := h.st.Export(pw)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", `attachment; filename="sms-backup.json"`)
	_, _ = w.Write(b)
}

func (h *Handler) backupImport(w http.ResponseWriter, r *http.Request) {
	if !h.checkCSRF(w, r) {
		return
	}
	f, _, err := r.FormFile("file")
	if err != nil {
		http.Redirect(w, r, "/ui/backup?msg="+urlQ("读取文件失败"), http.StatusSeeOther)
		return
	}
	defer f.Close()
	b, _ := io.ReadAll(io.LimitReader(f, 50<<20))
	n, restored, skipped, err := h.st.Import(b, r.FormValue("password"))
	if err != nil {
		http.Redirect(w, r, "/ui/backup?msg="+urlQ("导入失败："+err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/ui/backup?msg="+urlQ(fmt.Sprintf("导入成功，共 %d 台服务器，授权恢复 %d 条、跳过 %d 条（Agent 需重新下发信封）", n, restored, skipped)), http.StatusSeeOther)
}

type rateLimiter struct {
	mu     sync.Mutex
	hits   map[string][]time.Time
	limit  int
	window time.Duration
}

func newRateLimiter(limit int, window time.Duration) *rateLimiter {
	return &rateLimiter{hits: map[string][]time.Time{}, limit: limit, window: window}
}

func (l *rateLimiter) allow(key string) bool {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	keep := l.hits[key][:0]
	for _, t := range l.hits[key] {
		if now.Sub(t) < l.window {
			keep = append(keep, t)
		}
	}
	l.hits[key] = keep
	if len(keep) >= l.limit {
		return false
	}
	l.hits[key] = append(l.hits[key], now)
	return true
}

func (l *rateLimiter) reset(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.hits, key)
}

var loginLimiter = newRateLimiter(5, 10*time.Minute)
var registerLimiter = newRateLimiter(5, time.Hour)

func (h *Handler) register(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ip := h.clientIP(r)
	if !registerLimiter.allow(ip) {
		http.Error(w, "rate limited", http.StatusTooManyRequests)
		return
	}
	var body struct {
		Name   string `json:"name"`
		Token  string `json:"token"`
		Invite string `json:"invite_code"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body)
	if body.Name == "" {
		body.Name = "agent"
	}
	_ = body.Token
	_ = body.Invite
	http.Error(w, "agent registration is disabled; create agents in /ui/agents", http.StatusForbidden)
}

func (h *Handler) clientIP(r *http.Request) string {
	if h.trustProxy {
		if x := r.Header.Get("X-Forwarded-For"); x != "" {
			parts := strings.Split(x, ",")
			return strings.TrimSpace(parts[0])
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
