package web

import (
	"embed"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/Leevan-Zhang/ssh_mcp/internal/sshmux"
	"github.com/Leevan-Zhang/ssh_mcp/internal/store"
)

//go:embed all:templates all:static
var assets embed.FS

type Handler struct {
	st   *store.Store
	mux  *sshmux.Mux
	tpl  map[string]*template.Template
	sess map[string]bool
	mu   sync.Mutex
	base string
}

func New(st *store.Store, mux *sshmux.Mux, base string) *Handler {
	h := &Handler{st: st, mux: mux, tpl: map[string]*template.Template{}, sess: map[string]bool{}, base: base}
	for _, p := range []string{"overview", "servers", "agents", "sessions", "backup"} {
		h.tpl[p] = template.Must(template.ParseFS(assets, "templates/layout.html", "templates/"+p+".html"))
	}
	h.tpl["setup"] = template.Must(template.ParseFS(assets, "templates/setup.html"))
	h.tpl["login"] = template.Must(template.ParseFS(assets, "templates/login.html"))
	return h
}

func (h *Handler) authed(r *http.Request) bool {
	c, err := r.Cookie("sms_admin")
	if err != nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sess[c.Value]
}

func (h *Handler) needSetup() bool {
	ok, err := h.st.IsAdminSetup()
	return err != nil || !ok
}

func (h *Handler) Routes(mux *http.ServeMux) {
	mux.Handle("/ui/static/", http.StripPrefix("/ui/static/", http.FileServer(http.FS(assets))))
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
		if h.needSetup() {
			http.Redirect(w, r, "/ui/setup", http.StatusSeeOther)
			return
		}
		if !h.authed(r) {
			http.Redirect(w, r, "/ui/login", http.StatusSeeOther)
			return
		}
		next(w, r)
	}
}

func (h *Handler) setup(w http.ResponseWriter, r *http.Request) {
	if !h.needSetup() {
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
	if h.needSetup() {
		http.Redirect(w, r, "/ui/setup", http.StatusSeeOther)
		return
	}
	if r.Method == "POST" {
		if err := h.st.CheckAdminPassword(r.FormValue("password")); err != nil {
			h.tpl["login"].ExecuteTemplate(w, "content", map[string]any{"Err": "密码错误"})
			return
		}
		h.loginOK(w, r)
		return
	}
	h.tpl["login"].ExecuteTemplate(w, "content", nil)
}

func (h *Handler) loginOK(w http.ResponseWriter, r *http.Request) {
	tok := randToken()
	h.mu.Lock()
	h.sess[tok] = true
	h.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: "sms_admin", Value: tok, Path: "/", HttpOnly: true})
	http.Redirect(w, r, "/ui/", http.StatusSeeOther)
}

func (h *Handler) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie("sms_admin"); err == nil {
		h.mu.Lock()
		delete(h.sess, c.Value)
		h.mu.Unlock()
	}
	http.Redirect(w, r, "/ui/login", http.StatusSeeOther)
}

func (h *Handler) overview(w http.ResponseWriter, r *http.Request) {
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
		"Title": "概览", "Active": "overview", "BaseURL": h.base,
		"Stats": map[string]any{"Agents": len(agents), "Servers": len(servers), "Sessions": len(h.mux.ListSessions()), "TodayCmds": today},
	})
}

func (h *Handler) servers(w http.ResponseWriter, r *http.Request) {
	msg, test := "", ""
	if r.Method == "POST" {
		port, _ := strconv.Atoi(r.FormValue("port"))
		if port == 0 {
			port = 22
		}
		alias := r.FormValue("alias")
		err := h.st.CreateServer(alias, r.FormValue("host"), port, r.FormValue("username"), r.FormValue("auth_type"), r.FormValue("secret"))
		if err != nil && strings.Contains(err.Error(), "UNIQUE") {
			err = h.st.UpdateServer(alias, r.FormValue("host"), port, r.FormValue("username"), r.FormValue("auth_type"), r.FormValue("secret"))
		}
		if err != nil {
			msg = "保存失败：" + err.Error()
		} else {
			msg = "已保存 " + alias
		}
	}
	if d := r.URL.Query().Get("del"); d != "" {
		_ = h.st.DeleteServer(d)
		http.Redirect(w, r, "/ui/servers", http.StatusSeeOther)
		return
	}
	if t := r.URL.Query().Get("test"); t != "" {
		sv, err := h.st.GetServer(t)
		if err != nil {
			test = "读取失败：" + err.Error()
		} else if out := h.mux.Exec("__admin_test__", t, "echo SMS_OK", 10e9, 0); out.Status == "success" {
			test = t + " 连接成功：" + strings.TrimSpace(out.Output)
			_ = sv
		} else {
			test = t + " 连接失败：" + out.Output
		}
	}
	list, _ := h.st.ListServers()
	h.tpl["servers"].ExecuteTemplate(w, "layout", map[string]any{"Title": "服务器", "Active": "servers", "Servers": list, "Msg": msg, "TestResult": test})
}

func (h *Handler) agents(w http.ResponseWriter, r *http.Request) {
	data := map[string]any{"Title": "Agent", "Active": "agents"}
	if r.Method == "POST" {
		id, secret, env, err := h.st.RegisterAgent(r.FormValue("name"))
		if err != nil {
			data["Envelope"] = "创建失败：" + err.Error()
		} else {
			cred, _ := json.Marshal(map[string]string{"agent_id": id, "envelope": env, "server": h.base})
			data["Envelope"] = string(cred)
			data["NewName"] = r.FormValue("name")
			data["NewID"] = id
			_ = secret
		}
	}
	q := r.URL.Query()
	switch {
	case q.Get("disable") != "":
		_ = h.st.SetAgentStatus(q.Get("disable"), "disabled")
		http.Redirect(w, r, "/ui/agents", http.StatusSeeOther)
		return
	case q.Get("enable") != "":
		_ = h.st.SetAgentStatus(q.Get("enable"), "active")
		http.Redirect(w, r, "/ui/agents", http.StatusSeeOther)
		return
	case q.Get("del") != "":
		_ = h.st.DeleteAgent(q.Get("del"))
		http.Redirect(w, r, "/ui/agents", http.StatusSeeOther)
		return
	case q.Get("download") != "":
		id := q.Get("download")
		agents, _ := h.st.ListAgents()
		name := id
		for _, a := range agents {
			if a.ID == id {
				name = a.Name
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="agent-%s.json"`, name))
		_, _ = w.Write([]byte(fmt.Sprintf(`{"note":"re-download requires fresh envelope from registration; id=%s"}`, id)))
		return
	}
	data["Agents"], _ = h.st.ListAgents()
	data["Grants"], _ = h.st.ListGrants()
	h.tpl["agents"].ExecuteTemplate(w, "layout", data)
}

func (h *Handler) grants(w http.ResponseWriter, r *http.Request) {
	if r.Method == "POST" {
		_ = h.st.SetGrant(r.FormValue("agent_id"), r.FormValue("server"), true, true)
	}
	if r.URL.Query().Get("del") != "" {
		_ = h.st.DeleteGrant(r.URL.Query().Get("agent_id"), r.URL.Query().Get("server"))
	}
	http.Redirect(w, r, "/ui/agents", http.StatusSeeOther)
}

func (h *Handler) sessions(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("kill") != "" {
		h.mux.CloseSession(r.URL.Query().Get("agent_id"), r.URL.Query().Get("server"))
		http.Redirect(w, r, "/ui/sessions", http.StatusSeeOther)
		return
	}
	audit, _ := h.st.ListAudit(100, 0)
	h.tpl["sessions"].ExecuteTemplate(w, "layout", map[string]any{"Title": "会话与审计", "Active": "sessions", "Sessions": h.mux.ListSessions(), "Audit": audit})
}

func (h *Handler) backupPage(w http.ResponseWriter, r *http.Request) {
	h.tpl["backup"].ExecuteTemplate(w, "layout", map[string]any{"Title": "导入导出", "Active": "backup", "Msg": r.URL.Query().Get("msg")})
}

func (h *Handler) backupExport(w http.ResponseWriter, r *http.Request) {
	pw := r.URL.Query().Get("password")
	if pw == "" {
		pw = r.FormValue("password")
	}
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
	f, _, err := r.FormFile("file")
	if err != nil {
		http.Redirect(w, r, "/ui/backup?msg="+urlQ("读取文件失败"), http.StatusSeeOther)
		return
	}
	defer f.Close()
	b, _ := io.ReadAll(io.LimitReader(f, 50<<20))
	n, err := h.st.Import(b, r.FormValue("password"))
	if err != nil {
		http.Redirect(w, r, "/ui/backup?msg="+urlQ("导入失败："+err.Error()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/ui/backup?msg="+urlQ(fmt.Sprintf("导入成功，共 %d 台服务器（Agent 需重新下发信封）", n)), http.StatusSeeOther)
}

var regMu sync.Mutex
var regCount = map[string]int{}

func (h *Handler) register(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ip := clientIP(r)
	regMu.Lock()
	regCount[ip]++
	n := regCount[ip]
	regMu.Unlock()
	if n > 5 {
		http.Error(w, "rate limited", http.StatusTooManyRequests)
		return
	}
	var body struct {
		Name string `json:"name"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body)
	if body.Name == "" {
		body.Name = "agent"
	}
	id, _, env, err := h.st.RegisterAgent(body.Name)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"agent_id": id, "envelope": env, "server": h.base})
}

func clientIP(r *http.Request) string {
	if x := r.Header.Get("X-Forwarded-For"); x != "" {
		return strings.Split(x, ",")[0]
	}
	return r.RemoteAddr
}
