package store

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
	"golang.org/x/crypto/hkdf"
	"golang.org/x/crypto/pbkdf2"
	_ "modernc.org/sqlite"
)

type Store struct {
	db      *sql.DB
	master  []byte
	rsaPriv *rsa.PrivateKey
	dir     string
}

type Server struct {
	Alias     string `json:"alias"`
	Host      string `json:"host"`
	Port      int    `json:"port"`
	Username  string `json:"username"`
	AuthType  string `json:"auth_type"`
	CreatedAt string `json:"created_at"`
}

type ServerWithSecret struct {
	Server
	Secret string `json:"-"`
}

type Agent struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Status       string `json:"status"`
	CreatedAt    string `json:"created_at"`
	LastSeenAt   string `json:"last_seen_at"`
	LastActionAt string `json:"last_action_at"`
}

type VisibleServer struct {
	Alias     string `json:"alias"`
	Host      string `json:"host"`
	Port      int    `json:"port"`
	Username  string `json:"username"`
	AuthType  string `json:"auth_type"`
	AllowExec bool   `json:"allow_exec"`
	AllowSFTP bool   `json:"allow_sftp"`
}

type Grant struct {
	AgentID     string `json:"agent_id"`
	ServerAlias string `json:"server_alias"`
	AllowExec   bool   `json:"allow_exec"`
	AllowSFTP   bool   `json:"allow_sftp"`
}

type AuditEntry struct {
	ID        int64  `json:"id"`
	AgentID   string `json:"agent_id"`
	Server    string `json:"server_alias"`
	Command   string `json:"command"`
	ExitCode  int    `json:"exit_code"`
	Status    string `json:"status"`
	CreatedAt string `json:"created_at"`
}

func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	master, err := loadOrCreateMaster(dir)
	if err != nil {
		return nil, err
	}
	priv, err := loadOrCreateRSA(dir)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "sms.db"))
	if err != nil {
		return nil, err
	}
	s := &Store{db: db, master: master, rsaPriv: priv, dir: dir}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

func loadOrCreateMaster(dir string) ([]byte, error) {
	if v := os.Getenv("SMS_MASTER_KEY"); v != "" {
		b, err := base64.StdEncoding.DecodeString(v)
		if err != nil || len(b) != 32 {
			return nil, fmt.Errorf("SMS_MASTER_KEY must be base64 of 32 bytes")
		}
		return b, nil
	}
	p := filepath.Join(dir, "master.key")
	if b, err := os.ReadFile(p); err == nil {
		raw, err := base64.StdEncoding.DecodeString(string(b))
		if err != nil || len(raw) != 32 {
			return nil, fmt.Errorf("master.key corrupted")
		}
		return raw, nil
	}
	raw := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, raw); err != nil {
		return nil, err
	}
	if err := os.WriteFile(p, []byte(base64.StdEncoding.EncodeToString(raw)), 0o600); err != nil {
		return nil, err
	}
	return raw, nil
}

func loadOrCreateRSA(dir string) (*rsa.PrivateKey, error) {
	p := filepath.Join(dir, "server_rsa.pem")
	if b, err := os.ReadFile(p); err == nil {
		block, _ := pem.Decode(b)
		if block == nil {
			return nil, fmt.Errorf("server_rsa.pem corrupted")
		}
		return x509.ParsePKCS1PrivateKey(block.Bytes)
	}
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, err
	}
	b := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(priv)})
	if err := os.WriteFile(p, b, 0o600); err != nil {
		return nil, err
	}
	return priv, nil
}

func (s *Store) migrate() error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS servers(alias TEXT PRIMARY KEY, host TEXT NOT NULL, port INTEGER NOT NULL DEFAULT 22, username TEXT NOT NULL, auth_type TEXT NOT NULL, secret_blob BLOB NOT NULL, created_at TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS agents(id TEXT PRIMARY KEY, name TEXT NOT NULL, token_hash TEXT NOT NULL, status TEXT NOT NULL DEFAULT 'active', created_at TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS grants(agent_id TEXT NOT NULL, server_alias TEXT NOT NULL, allow_exec INTEGER NOT NULL DEFAULT 1, allow_sftp INTEGER NOT NULL DEFAULT 1, PRIMARY KEY(agent_id, server_alias))`,
		`CREATE TABLE IF NOT EXISTS audit_log(id INTEGER PRIMARY KEY AUTOINCREMENT, agent_id TEXT NOT NULL, server_alias TEXT NOT NULL, command TEXT NOT NULL, exit_code INTEGER NOT NULL DEFAULT 0, status TEXT NOT NULL, created_at TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS meta(k TEXT PRIMARY KEY, v TEXT NOT NULL)`,
	}
	for _, q := range stmts {
		if _, err := s.db.Exec(q); err != nil {
			return err
		}
	}
	for _, col := range []string{"last_seen_at", "last_action_at"} {
		if err := s.addColumnIfMissing("agents", col); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) addColumnIfMissing(table, column string) error {
	rows, err := s.db.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return err
	}
	found := false
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		if name == column {
			found = true
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if found {
		return nil
	}
	_, err = s.db.Exec(`ALTER TABLE ` + table + ` ADD COLUMN ` + column + ` TEXT NOT NULL DEFAULT ''`)
	return err
}

func (s *Store) serverKey(alias string) ([]byte, error) {
	h := hkdf.New(sha256.New, s.master, nil, []byte("sms-server-key:"+alias))
	k := make([]byte, 32)
	if _, err := io.ReadFull(h, k); err != nil {
		return nil, err
	}
	return k, nil
}

func aesSeal(key, plaintext []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	g, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, g.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, err
	}
	return append(nonce, g.Seal(nil, nonce, plaintext, nil)...), nil
}

func aesOpen(key, blob []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	g, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	n := g.NonceSize()
	if len(blob) < n {
		return nil, fmt.Errorf("ciphertext too short")
	}
	return g.Open(nil, blob[:n], blob[n:], nil)
}

func (s *Store) SealEnvelope(secret []byte) (string, error) {
	ct, err := rsa.EncryptOAEP(sha256.New(), rand.Reader, &s.rsaPriv.PublicKey, secret, nil)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(ct), nil
}

func (s *Store) OpenEnvelope(env string) ([]byte, error) {
	ct, err := base64.StdEncoding.DecodeString(env)
	if err != nil {
		return nil, err
	}
	return rsa.DecryptOAEP(sha256.New(), rand.Reader, s.rsaPriv, ct, nil)
}

func nowStr() string { return time.Now().UTC().Format(time.RFC3339) }

func (s *Store) CreateServer(alias, host string, port int, username, authType, secret string) error {
	k, err := s.serverKey(alias)
	if err != nil {
		return err
	}
	blob, err := aesSeal(k, []byte(secret))
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO servers(alias,host,port,username,auth_type,secret_blob,created_at) VALUES(?,?,?,?,?,?,?)`,
		alias, host, port, username, authType, blob, nowStr())
	return err
}

func (s *Store) UpdateServer(alias, host string, port int, username, authType, secret string) error {
	k, err := s.serverKey(alias)
	if err != nil {
		return err
	}
	blob, err := aesSeal(k, []byte(secret))
	if err != nil {
		return err
	}
	r, err := s.db.Exec(`UPDATE servers SET host=?,port=?,username=?,auth_type=?,secret_blob=? WHERE alias=?`,
		host, port, username, authType, blob, alias)
	if err != nil {
		return err
	}
	n, _ := r.RowsAffected()
	if n == 0 {
		return fmt.Errorf("server not found")
	}
	return nil
}

func (s *Store) DeleteServer(alias string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM grants WHERE server_alias=?`, alias); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM servers WHERE alias=?`, alias); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) ListServers() ([]Server, error) {
	rows, err := s.db.Query(`SELECT alias,host,port,username,auth_type,created_at FROM servers ORDER BY alias`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Server
	for rows.Next() {
		var sv Server
		if err := rows.Scan(&sv.Alias, &sv.Host, &sv.Port, &sv.Username, &sv.AuthType, &sv.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, sv)
	}
	return out, rows.Err()
}

// VisibleServers returns the servers the agent may address, each with its
// effective permissions. Servers without a grant row are omitted entirely —
// the agent must use sms_list_servers to discover names, so omission (not a
// name leak) is the correct unknown-server signal.
func (s *Store) VisibleServers(agentID string) ([]VisibleServer, error) {
	rows, err := s.db.Query(`SELECT s.alias,s.host,s.port,s.username,s.auth_type,g.allow_exec,g.allow_sftp
		FROM servers s JOIN grants g ON g.server_alias=s.alias AND g.agent_id=? ORDER BY s.alias`, agentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []VisibleServer
	for rows.Next() {
		var v VisibleServer
		var ex, sf int
		if err := rows.Scan(&v.Alias, &v.Host, &v.Port, &v.Username, &v.AuthType, &ex, &sf); err != nil {
			return nil, err
		}
		v.AllowExec = ex == 1
		v.AllowSFTP = sf == 1
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *Store) GetServer(alias string) (*ServerWithSecret, error) {
	row := s.db.QueryRow(`SELECT alias,host,port,username,auth_type,secret_blob,created_at FROM servers WHERE alias=?`, alias)
	var sv ServerWithSecret
	var blob []byte
	if err := row.Scan(&sv.Alias, &sv.Host, &sv.Port, &sv.Username, &sv.AuthType, &blob, &sv.CreatedAt); err != nil {
		return nil, err
	}
	k, err := s.serverKey(alias)
	if err != nil {
		return nil, err
	}
	pt, err := aesOpen(k, blob)
	if err != nil {
		return nil, err
	}
	sv.Secret = string(pt)
	return &sv, nil
}

func (s *Store) RegisterAgent(name string) (id, secret, envelope string, err error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", "", "", fmt.Errorf("agent name required")
	}
	if len([]rune(name)) > 64 {
		return "", "", "", fmt.Errorf("agent name too long")
	}
	for _, r := range name {
		if r < 32 || r == 127 {
			return "", "", "", fmt.Errorf("agent name has invalid characters")
		}
	}
	id = uuid.NewString()
	raw := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, raw); err != nil {
		return "", "", "", err
	}
	secret = base64.StdEncoding.EncodeToString(raw)
	hash, err := bcrypt.GenerateFromPassword([]byte(secret), bcrypt.DefaultCost)
	if err != nil {
		return "", "", "", err
	}
	env, err := s.SealEnvelope([]byte(secret))
	if err != nil {
		return "", "", "", err
	}
	_, err = s.db.Exec(`INSERT INTO agents(id,name,token_hash,status,created_at) VALUES(?,?,?,?,?)`,
		id, name, string(hash), "active", nowStr())
	if err != nil {
		return "", "", "", err
	}
	return id, secret, env, nil
}

func (s *Store) AuthAgent(id, envelope string) error {
	var hash, status string
	err := s.db.QueryRow(`SELECT token_hash,status FROM agents WHERE id=?`, id).Scan(&hash, &status)
	if err != nil {
		return fmt.Errorf("unknown agent")
	}
	if status != "active" {
		return fmt.Errorf("agent disabled")
	}
	secret, err := s.OpenEnvelope(envelope)
	if err != nil {
		return fmt.Errorf("bad envelope")
	}
	if err := bcrypt.CompareHashAndPassword([]byte(hash), secret); err != nil {
		return fmt.Errorf("bad credentials")
	}
	return nil
}

func (s *Store) ListAgents() ([]Agent, error) {
	rows, err := s.db.Query(`SELECT id,name,status,created_at,last_seen_at,last_action_at FROM agents ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Agent
	for rows.Next() {
		var a Agent
		if err := rows.Scan(&a.ID, &a.Name, &a.Status, &a.CreatedAt, &a.LastSeenAt, &a.LastActionAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) GetAgent(id string) (*Agent, error) {
	var a Agent
	err := s.db.QueryRow(`SELECT id,name,status,created_at,last_seen_at,last_action_at FROM agents WHERE id=?`, id).
		Scan(&a.ID, &a.Name, &a.Status, &a.CreatedAt, &a.LastSeenAt, &a.LastActionAt)
	if err != nil {
		return nil, err
	}
	return &a, nil
}

func (s *Store) TouchAgentSeen(id string) {
	_, _ = s.db.Exec(`UPDATE agents SET last_seen_at=? WHERE id=?`, nowStr(), id)
}

func (s *Store) TouchAgentAction(id string) {
	_, _ = s.db.Exec(`UPDATE agents SET last_action_at=? WHERE id=?`, nowStr(), id)
}

func (s *Store) SetAgentStatus(id, status string) error {
	_, err := s.db.Exec(`UPDATE agents SET status=? WHERE id=?`, status, id)
	return err
}

func (s *Store) DeleteAgent(id string) error {
	_, err := s.db.Exec(`DELETE FROM agents WHERE id=?`, id)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`DELETE FROM grants WHERE agent_id=?`, id)
	return err
}

func (s *Store) hasAgent(agentID string) bool {
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM agents WHERE id=?`, agentID).Scan(&n); err != nil {
		return false
	}
	return n > 0
}

func (s *Store) HasServer(alias string) bool {
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM servers WHERE alias=?`, alias).Scan(&n); err != nil {
		return false
	}
	return n > 0
}

func (s *Store) SetGrant(agentID, alias string, allowExec, allowSFTP bool) error {
	if !s.hasAgent(agentID) {
		return fmt.Errorf("unknown agent %q", agentID)
	}
	if !s.HasServer(alias) {
		return fmt.Errorf("unknown server %q", alias)
	}
	ex, sftp := 0, 0
	if allowExec {
		ex = 1
	}
	if allowSFTP {
		sftp = 1
	}
	_, err := s.db.Exec(`INSERT INTO grants(agent_id,server_alias,allow_exec,allow_sftp) VALUES(?,?,?,?) ON CONFLICT(agent_id,server_alias) DO UPDATE SET allow_exec=excluded.allow_exec, allow_sftp=excluded.allow_sftp`,
		agentID, alias, ex, sftp)
	return err
}

func (s *Store) DeleteGrant(agentID, alias string) error {
	_, err := s.db.Exec(`DELETE FROM grants WHERE agent_id=? AND server_alias=?`, agentID, alias)
	return err
}

func (s *Store) ListGrants() ([]Grant, error) {
	rows, err := s.db.Query(`SELECT agent_id,server_alias,allow_exec,allow_sftp FROM grants`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Grant
	for rows.Next() {
		var g Grant
		var ex, sf int
		if err := rows.Scan(&g.AgentID, &g.ServerAlias, &ex, &sf); err != nil {
			return nil, err
		}
		g.AllowExec = ex == 1
		g.AllowSFTP = sf == 1
		out = append(out, g)
	}
	return out, rows.Err()
}

func (s *Store) CheckGrant(agentID, alias string, sftp bool) error {
	var ex, sf int
	err := s.db.QueryRow(`SELECT allow_exec,allow_sftp FROM grants WHERE agent_id=? AND server_alias=?`, agentID, alias).Scan(&ex, &sf)
	if err != nil {
		if s.HasServer(alias) {
			return fmt.Errorf("no access to server %q", alias)
		}
		return fmt.Errorf("unknown server %q (use sms_list_servers to see available servers)", alias)
	}
	if sftp {
		if sf != 1 {
			return fmt.Errorf("sftp not allowed on %q", alias)
		}
		return nil
	}
	if ex != 1 {
		return fmt.Errorf("exec not allowed on %q", alias)
	}
	return nil
}

func truncateRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

func (s *Store) Log(agentID, alias, command, status string, exitCode int) {
	cmd := truncateRunes(command, 2000)
	_, _ = s.db.Exec(`INSERT INTO audit_log(agent_id,server_alias,command,exit_code,status,created_at) VALUES(?,?,?,?,?,?)`,
		agentID, alias, cmd, exitCode, status, nowStr())
}

func (s *Store) ListAudit(limit, offset int) ([]AuditEntry, error) {
	rows, err := s.db.Query(`SELECT id,agent_id,server_alias,command,exit_code,status,created_at FROM audit_log ORDER BY id DESC LIMIT ? OFFSET ?`, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditEntry
	for rows.Next() {
		var e AuditEntry
		if err := rows.Scan(&e.ID, &e.AgentID, &e.Server, &e.Command, &e.ExitCode, &e.Status, &e.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *Store) IsAdminSetup() (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM meta WHERE k='admin_hash'`).Scan(&n)
	return n > 0, err
}

func validateAdminPassword(pw string) error {
	if len([]rune(pw)) < 12 {
		return fmt.Errorf("password too short (min 12)")
	}
	return nil
}

func (s *Store) SetAdminPassword(pw string) error {
	if err := validateAdminPassword(pw); err != nil {
		return err
	}
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM meta WHERE k='admin_hash'`).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return fmt.Errorf("admin already set up")
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO meta(k,v) VALUES('admin_hash',?)`, string(hash))
	return err
}

func (s *Store) ChangeAdminPassword(old, new string) error {
	if err := s.CheckAdminPassword(old); err != nil {
		return err
	}
	if err := validateAdminPassword(new); err != nil {
		return err
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(new), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`UPDATE meta SET v=? WHERE k='admin_hash'`, string(hash))
	return err
}

func (s *Store) CheckAdminPassword(pw string) error {
	var hash string
	if err := s.db.QueryRow(`SELECT v FROM meta WHERE k='admin_hash'`).Scan(&hash); err != nil {
		return fmt.Errorf("admin not set up")
	}
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(pw))
}

type backupServer struct {
	Alias    string `json:"alias"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Username string `json:"username"`
	AuthType string `json:"auth_type"`
	Secret   string `json:"secret"`
}

type backupPayload struct {
	Servers []backupServer `json:"servers"`
	Grants  []Grant        `json:"grants"`
}

type backupFile struct {
	Version int    `json:"version"`
	Salt    string `json:"salt"`
	Nonce   string `json:"nonce"`
	Data    string `json:"data"`
}

func (s *Store) Export(password string) ([]byte, error) {
	if len([]rune(password)) < 12 {
		return nil, fmt.Errorf("export password too short (min 12)")
	}
	rows, err := s.db.Query(`SELECT alias FROM servers`)
	if err != nil {
		return nil, err
	}
	var aliases []string
	for rows.Next() {
		var a string
		if err := rows.Scan(&a); err != nil {
			rows.Close()
			return nil, err
		}
		aliases = append(aliases, a)
	}
	rows.Close()
	p := backupPayload{}
	for _, a := range aliases {
		sv, err := s.GetServer(a)
		if err != nil {
			return nil, err
		}
		p.Servers = append(p.Servers, backupServer{Alias: sv.Alias, Host: sv.Host, Port: sv.Port, Username: sv.Username, AuthType: sv.AuthType, Secret: sv.Secret})
	}
	p.Grants, err = s.ListGrants()
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	salt := make([]byte, 16)
	if _, err := io.ReadFull(rand.Reader, salt); err != nil {
		return nil, err
	}
	key := pbkdf2.Key([]byte(password), salt, 210000, 32, sha256.New)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	g, _ := cipher.NewGCM(block)
	nonce := make([]byte, g.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, err
	}
	bf := backupFile{Version: 1, Salt: base64.StdEncoding.EncodeToString(salt),
		Nonce: base64.StdEncoding.EncodeToString(nonce),
		Data:  base64.StdEncoding.EncodeToString(g.Seal(nil, nonce, raw, nil))}
	return json.MarshalIndent(bf, "", "  ")
}

func (s *Store) Import(data []byte, password string) (servers, grantsRestored, grantsSkipped int, err error) {
	var bf backupFile
	if err := json.Unmarshal(data, &bf); err != nil {
		return 0, 0, 0, fmt.Errorf("bad backup file")
	}
	salt, err := base64.StdEncoding.DecodeString(bf.Salt)
	if err != nil {
		return 0, 0, 0, err
	}
	nonce, err := base64.StdEncoding.DecodeString(bf.Nonce)
	if err != nil {
		return 0, 0, 0, err
	}
	ct, err := base64.StdEncoding.DecodeString(bf.Data)
	if err != nil {
		return 0, 0, 0, err
	}
	key := pbkdf2.Key([]byte(password), salt, 210000, 32, sha256.New)
	block, err := aes.NewCipher(key)
	if err != nil {
		return 0, 0, 0, err
	}
	g, _ := cipher.NewGCM(block)
	pt, err := g.Open(nil, nonce, ct, nil)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("wrong password or corrupted file")
	}
	var p backupPayload
	if err := json.Unmarshal(pt, &p); err != nil {
		return 0, 0, 0, fmt.Errorf("bad backup payload")
	}
	if err := s.writeAutoBackup(password); err != nil {
		return 0, 0, 0, err
	}
	for _, bs := range p.Servers {
		if bs.Alias == "" {
			continue
		}
		k, err := s.serverKey(bs.Alias)
		if err != nil {
			return servers, grantsRestored, grantsSkipped, err
		}
		blob, err := aesSeal(k, []byte(bs.Secret))
		if err != nil {
			return servers, grantsRestored, grantsSkipped, err
		}
		_, err = s.db.Exec(`INSERT INTO servers(alias,host,port,username,auth_type,secret_blob,created_at) VALUES(?,?,?,?,?,?,?) ON CONFLICT(alias) DO UPDATE SET host=excluded.host,port=excluded.port,username=excluded.username,auth_type=excluded.auth_type,secret_blob=excluded.secret_blob`,
			bs.Alias, bs.Host, bs.Port, bs.Username, bs.AuthType, blob, nowStr())
		if err != nil {
			return servers, grantsRestored, grantsSkipped, err
		}
		servers++
	}
	for _, gr := range p.Grants {
		if gr.AgentID == "" || gr.ServerAlias == "" {
			grantsSkipped++
			continue
		}
		if !s.hasAgent(gr.AgentID) || !s.HasServer(gr.ServerAlias) {
			grantsSkipped++
			continue
		}
		if err := s.SetGrant(gr.AgentID, gr.ServerAlias, gr.AllowExec, gr.AllowSFTP); err != nil {
			grantsSkipped++
			continue
		}
		grantsRestored++
	}
	return servers, grantsRestored, grantsSkipped, nil
}

func (s *Store) writeAutoBackup(password string) error {
	enc, err := s.Export(password)
	if err != nil {
		return err
	}
	name := "auto-backup-" + time.Now().UTC().Format("20060102-150405") + "-" + uuid.NewString()[:8] + ".enc"
	if err := os.WriteFile(filepath.Join(s.dir, name), enc, 0o600); err != nil {
		return err
	}
	return s.pruneAutoBackups(10)
}

func (s *Store) pruneAutoBackups(keep int) error {
	entries, err := filepath.Glob(filepath.Join(s.dir, "auto-backup-*.enc"))
	if err != nil {
		return err
	}
	if len(entries) <= keep {
		return nil
	}
	for i := 0; i < len(entries)-keep; i++ {
		_ = os.Remove(entries[i])
	}
	return nil
}

func (s *Store) snapshotPlain() ([]byte, error) {
	rows, err := s.db.Query(`SELECT alias FROM servers`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	p := backupPayload{}
	for rows.Next() {
		var a string
		if err := rows.Scan(&a); err != nil {
			return nil, err
		}
		sv, err := s.GetServer(a)
		if err != nil {
			return nil, err
		}
		p.Servers = append(p.Servers, backupServer{Alias: sv.Alias, Host: sv.Host, Port: sv.Port, Username: sv.Username, AuthType: sv.AuthType, Secret: sv.Secret})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	p.Grants, err = s.ListGrants()
	if err != nil {
		return nil, err
	}
	return json.MarshalIndent(p, "", "  ")
}
