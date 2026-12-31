package auth

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/xdg-go/scram"
)

func conversation(t *testing.T, s *Store, p Principal, password string) (*Conversation, []byte) {
	t.Helper()
	client, err := scram.SHA256.NewClient(p.Username, password, "")
	if err != nil {
		t.Fatal(err)
	}
	c := client.NewConversation()
	first, err := c.Step("")
	if err != nil {
		t.Fatal(err)
	}
	login, out, err := s.Start(p.Database, SHA256, []byte(first))
	if err != nil {
		t.Fatal(err)
	}
	last, err := c.Step(string(out))
	if err != nil {
		t.Fatal(err)
	}
	return login, []byte(last)
}

func TestPrivateStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private", "users.json")
	s, err := Open(path)
	if err != nil || !s.Empty() || s.Active(nil) {
		t.Fatal(err)
	}
	p := Principal{"app", "admin"}
	const password = "synthetic-test-password"
	if err := s.Set(p, password, ""); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil || bytes.Contains(data, []byte(password)) || bytes.Contains(data, []byte("password")) || !bytes.Contains(data, []byte("storedKey")) || !bytes.Contains(data, []byte("serverKey")) {
		t.Fatal("unexpected verifier format")
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	login, proof := conversation(t, s, p, password)
	account, _, err := login.Finish(proof)
	if err != nil || !s.Active(account) {
		t.Fatal(err)
	}
	login, proof = conversation(t, s, p, password)
	if err := s.Set(Principal{"app", "other"}, password, ""); err != nil || !s.Active(account) {
		t.Fatal("unrelated login revoked", err)
	}
	if err := s.Set(p, "changed", ""); err != nil || s.Active(account) {
		t.Fatal("stale account active", err)
	}
	if _, _, err := login.Finish(proof); err != ErrLogin {
		t.Fatal("pending login survived rotation", err)
	}
	login, proof = conversation(t, s, p, password)
	if _, _, err := login.Finish(proof); err != ErrLogin {
		t.Fatal("old password accepted", err)
	}
	if err := s.Delete(p); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil || s.Lookup(p) != nil || s.Empty() {
		t.Fatal("deletion did not persist", err)
	}
}

func TestRejectBadStoreAndCredentials(t *testing.T) {
	path := filepath.Join(t.TempDir(), "users.json")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []Principal{{}, {"app", "$external"}, {"app", "admin\x00"}, {"", "admin"}} {
		if s.Set(p, "x", "") != ErrInvalid || s.Delete(p) != ErrInvalid {
			t.Fatal(p)
		}
	}
	p := Principal{"app", "admin"}
	for _, pass := range []string{"", "bad\x00", "\u00AD"} {
		if s.Set(p, pass, "") != ErrInvalid {
			t.Fatal("invalid password accepted")
		}
	}
	for _, payload := range []string{"", "invalid", "n,,n=anonymous,r=xyz"} {
		if _, _, err := s.Start("admin", SHA256, []byte(payload)); err != ErrLogin {
			t.Fatal("invalid login accepted")
		}
	}
	if err := s.Set(p, "good", ""); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path); err != ErrStore {
		t.Fatal("accepted public file")
	}
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"bad", `{"version":1,"users":[null]}`, `{"version":1,"users":[{"username":"app","authSource":"admin","password":"bad"}]}`, `{"version":1,"users":[]} {}`} {
		if err := os.WriteFile(path, []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(path); err != ErrStore {
			t.Fatal("invalid file accepted", err)
		}
	}
	if _, err := Open(filepath.Dir(path)); err != ErrStore {
		t.Fatal("accepted directory")
	}
	old := s.Lookup(p)
	s.path = filepath.Join(path, "child")
	if s.Delete(p) != ErrStore || !s.Active(old) {
		t.Fatal("published failed write")
	}
}

func TestSealedCredential(t *testing.T) {
	path := filepath.Join(t.TempDir(), "users.json")
	p := Principal{"app", "shop"}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	const password = "test:only/@%+ 中文"
	if err := s.Set(p, password, "forward"); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	original := s.Lookup(p)
	if got, err := s.Credential(original); err != nil || got != password {
		t.Fatal("credential did not survive restart")
	}
	key := path + ".key"
	if st, err := os.Stat(key); err != nil || st.Mode().Perm() != 0600 || st.Size() != 32 {
		t.Fatal("invalid key permissions", err)
	}
	if err := s.Set(p, "new-password", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Credential(original); err != ErrLogin {
		t.Fatal("revoked credential still usable")
	}
	if err := os.WriteFile(key, bytes.Repeat([]byte{17}, 32), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path); err != ErrStore {
		t.Fatal("wrong key accepted")
	}
	if err := os.Rename(key, key+".backup"); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path); err != ErrStore {
		t.Fatal("missing key silently replaced")
	}
}
