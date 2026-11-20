package store

import (
	"os"
	"path/filepath"
	"testing"
)

func testStore(t *testing.T) *Store {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("SMS_MASTER_KEY", "")
	st, err := Open(filepath.Join(dir, "data"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func TestServerRoundtrip(t *testing.T) {
	st := testStore(t)
	if err := st.CreateServer("a", "h", 22, "u", "password", "s3cret"); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetServer("a")
	if err != nil {
		t.Fatal(err)
	}
	if got.Secret != "s3cret" || got.Host != "h" || got.Port != 22 {
		t.Fatalf("bad roundtrip: %+v", got)
	}
	if err := st.UpdateServer("a", "h2", 2222, "u2", "password", "n3w"); err != nil {
		t.Fatal(err)
	}
	got, _ = st.GetServer("a")
	if got.Secret != "n3w" || got.Host != "h2" || got.Port != 2222 {
		t.Fatalf("bad update: %+v", got)
	}
}

func TestMasterKeyEnv(t *testing.T) {
	t.Setenv("SMS_MASTER_KEY", "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=")
	dir := t.TempDir()
	st, err := Open(filepath.Join(dir, "d"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.CreateServer("a", "h", 22, "u", "password", "x"); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetServer("a")
	if err != nil || got.Secret != "x" {
		t.Fatalf("env master key roundtrip failed: %v %+v", err, got)
	}
}

func TestAgentAuthAndEnvelope(t *testing.T) {
	st := testStore(t)
	id, secret, env, err := st.RegisterAgent("ag1")
	if err != nil {
		t.Fatal(err)
	}
	if id == "" || secret == "" || env == "" {
		t.Fatal("empty credentials")
	}
	if err := st.AuthAgent(id, env); err != nil {
		t.Fatalf("auth failed: %v", err)
	}
	if err := st.AuthAgent(id, "bogus"); err == nil {
		t.Fatal("bogus envelope should fail")
	}
	raw, err := st.OpenEnvelope(env)
	if err != nil || string(raw) != secret {
		t.Fatal("envelope open mismatch")
	}
}

func TestGrants(t *testing.T) {
	st := testStore(t)
	id, _, env, _ := st.RegisterAgent("g1")
	_ = env
	if err := st.CreateServer("s1", "h", 22, "u", "password", "p"); err != nil {
		t.Fatal(err)
	}
	if err := st.CheckGrant(id, "s1", false); err == nil {
		t.Fatal("grant should not exist")
	}
	if err := st.SetGrant(id, "s1", true, false); err != nil {
		t.Fatal(err)
	}
	if err := st.CheckGrant(id, "s1", false); err != nil {
		t.Fatal(err)
	}
	if err := st.CheckGrant(id, "s1", true); err == nil {
		t.Fatal("sftp should be denied")
	}
}

func TestExportImport(t *testing.T) {
	st := testStore(t)
	_ = st.CreateServer("s1", "h1", 22, "u", "password", "pw1")
	_ = st.CreateServer("s2", "h2", 2222, "u2", "key", "KEYDATA")
	id, _, _, _ := st.RegisterAgent("x")
	_ = st.SetGrant(id, "s1", true, true)
	b, err := st.Export("test123")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Import(b, "wrong"); err == nil {
		t.Fatal("wrong password should fail")
	}
	_ = st.DeleteServer("s1")
	_ = st.DeleteServer("s2")
	n, err := st.Import(b, "test123")
	if err != nil || n != 2 {
		t.Fatalf("import failed: %v n=%d", err, n)
	}
	got, err := st.GetServer("s2")
	if err != nil || got.Secret != "KEYDATA" {
		t.Fatalf("secret mismatch: %v %+v", err, got)
	}
	if _, err := os.Stat(filepath.Join(st.dir, "auto-backup-")); err == nil {
		t.Fatal("unexpected")
	}
	_ = id
}
