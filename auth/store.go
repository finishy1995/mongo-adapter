// Package auth keeps MongoDB SCRAM verifiers for application sockets.
package auth

import (
	"bytes"
	"crypto/cipher"
	"crypto/md5" // Required by MongoDB SCRAM-SHA-1 password preparation.
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"github.com/xdg-go/scram"
	"github.com/xdg-go/stringprep"
)

const (
	SHA256  = "SCRAM-SHA-256"
	SHA1    = "SCRAM-SHA-1"
	maxFile = 8 << 20
)

var (
	ErrInvalid = errors.New("invalid MongoDB account or password")
	ErrStore   = errors.New("cannot read or persist private account data")
	ErrLogin   = errors.New("authentication failed")
)

type Principal struct {
	Username string `json:"username"`
	Database string `json:"authSource"`
}

func (p Principal) Valid() bool {
	return valid(p.Username, 512) && valid(p.Database, 63) && p.Database != "$external" && !strings.ContainsAny(p.Database, "/\\. ")
}

func valid(s string, limit int) bool {
	return len(s) > 0 && len(s) <= limit && utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

type verifier struct {
	Salt       []byte `json:"salt"`
	Iterations int    `json:"iterations"`
	StoredKey  []byte `json:"storedKey"`
	ServerKey  []byte `json:"serverKey"`
}

func (v verifier) valid(size int) bool {
	return len(v.Salt) == 24 && v.Iterations >= 4096 && v.Iterations <= 1_000_000 &&
		len(v.StoredKey) == size && len(v.ServerKey) == size
}

// Accounts are immutable. Replacing one revokes exactly its existing sockets,
// including pending SASL conversations and writes waiting for a switch.
type Account struct {
	Principal
	Modern  verifier `json:"SCRAM-SHA-256"`
	Legacy  verifier `json:"SCRAM-SHA-1"`
	Forward string   `json:"forward,omitempty"`
	Sealed  []byte   `json:"sealed,omitempty"`
}

type disk struct {
	Version int        `json:"version"`
	Users   []*Account `json:"users"`
}

type accounts struct {
	entries map[Principal]*Account
	version uint64
}

type Store struct {
	path  string
	mu    sync.Mutex
	key   cipher.AEAD
	users atomic.Pointer[accounts]
}

func Open(path string) (*Store, error) {
	s := &Store{path: path}
	users := make(map[Principal]*Account)
	s.users.Store(&accounts{entries: users})
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return s, nil // Empty registry denies all application access.
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > maxFile {
		return nil, ErrStore
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, ErrStore
	}
	var file disk
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if dec.Decode(&file) != nil || dec.Decode(new(any)) != io.EOF || file.Version != 2 || file.Users == nil {
		return nil, ErrStore
	}
	for _, user := range file.Users {
		if user == nil || !user.Valid() || !user.Modern.valid(32) || !user.Legacy.valid(20) || users[user.Principal] != nil {
			return nil, ErrStore
		}
		if len(user.Sealed) == 0 || s.loadKey(false) != nil {
			return nil, ErrStore
		}
		plain, err := s.key.Open(nil, nil, user.Sealed, user.binding())
		clear(plain)
		if err != nil || len(plain) == 0 || len(plain) > 4096 {
			return nil, ErrStore
		}
		users[user.Principal] = user
	}
	return s, nil
}

func (s *Store) Lookup(p Principal) *Account { return s.users.Load().entries[p] }
func (s *Store) Version() uint64             { return s.users.Load().version }
func (s *Store) Empty() bool                 { return len(s.users.Load().entries) == 0 }

func (s *Store) Active(a *Account) bool {
	return a != nil && s.Lookup(a.Principal) == a
}

func derive(client *scram.Client, iterations int) (verifier, error) {
	salt := make([]byte, 24)
	rand.Read(salt)
	c, err := client.GetStoredCredentialsWithError(scram.KeyFactors{Salt: string(salt), Iters: iterations})
	if err != nil {
		return verifier{}, ErrInvalid
	}
	return verifier{salt, iterations, c.StoredKey, c.ServerKey}, nil
}

func (s *Store) Set(p Principal, password, forward string) error {
	if !p.Valid() || !valid(password, 4096) {
		return ErrInvalid
	}
	prepared, err := stringprep.SASLprep.Prepare(password)
	if err != nil || prepared == "" {
		return ErrInvalid
	}
	// MongoDB normalizes only the password for SHA-256. The legacy
	// mechanism takes a username-dependent pre-digest as its input.
	modern, err := scram.SHA256.NewClientUnprepped(p.Username, prepared, "")
	if err != nil {
		return ErrInvalid
	}
	digest := md5.Sum([]byte(p.Username + ":mongo:" + password))
	legacy, err := scram.SHA1.NewClientUnprepped(p.Username, hex.EncodeToString(digest[:]), "")
	if err != nil {
		return ErrInvalid
	}
	a := &Account{Principal: p, Forward: forward}
	if a.Modern, err = derive(modern, 15000); err != nil {
		return err
	}
	if a.Legacy, err = derive(legacy, 10000); err != nil {
		return err
	}
	if err := s.seal(a, password); err != nil {
		return err
	}
	return s.replace(p, a)
}

func (s *Store) Delete(p Principal) error {
	if !p.Valid() {
		return ErrInvalid
	}
	return s.replace(p, nil)
}

func (s *Store) replace(p Principal, a *Account) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	old := s.users.Load()
	next := maps.Clone(old.entries)
	if a == nil {
		delete(next, p)
	} else {
		next[p] = a
	}
	file := disk{Version: 2, Users: make([]*Account, 0, len(next))}
	for _, user := range next {
		file.Users = append(file.Users, user)
	}
	data, err := json.Marshal(file)
	if err != nil || len(data) > maxFile || !s.persist(data) {
		return ErrStore
	}
	s.users.Store(&accounts{entries: next, version: old.version + 1})
	return nil
}

func (s *Store) persist(data []byte) bool {
	dir := filepath.Dir(s.path)
	if os.MkdirAll(dir, 0700) != nil {
		return false
	}
	f, err := os.CreateTemp(dir, ".scram-*") // mode 0600, same filesystem
	if err != nil {
		return false
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	return f.Close() == nil && err == nil && os.Rename(f.Name(), s.path) == nil
}

// Conversation owns only the derived verifier for this one login attempt.
type Conversation struct {
	conversation *scram.ServerConversation
	account      *Account
	store        *Store
}

func (s *Store) Start(database, mechanism string, payload []byte) (*Conversation, []byte, error) {
	hash := scram.SHA256
	if mechanism == SHA1 {
		hash = scram.SHA1
	} else if mechanism != SHA256 {
		return nil, nil, ErrLogin
	}
	c := &Conversation{store: s}
	server, err := hash.NewServer(func(username string) (scram.StoredCredentials, error) {
		c.account = s.Lookup(Principal{Username: username, Database: database})
		if c.account == nil {
			return scram.StoredCredentials{}, ErrLogin
		}
		v := c.account.Modern
		if mechanism == SHA1 {
			v = c.account.Legacy
		}
		return scram.StoredCredentials{KeyFactors: scram.KeyFactors{Salt: string(v.Salt), Iters: v.Iterations}, StoredKey: v.StoredKey, ServerKey: v.ServerKey}, nil
	})
	if err != nil {
		return nil, nil, ErrLogin
	}
	c.conversation = server.NewConversation()
	out, err := c.conversation.Step(string(payload))
	if err != nil || c.conversation.AuthzID() != "" {
		return nil, nil, ErrLogin
	}
	return c, []byte(out), nil
}

func (c *Conversation) Finish(payload []byte) (*Account, []byte, error) {
	out, err := c.conversation.Step(string(payload))
	if err != nil || !c.conversation.Valid() || !c.store.Active(c.account) {
		return nil, nil, ErrLogin
	}
	return c.account, []byte(out), nil
}
