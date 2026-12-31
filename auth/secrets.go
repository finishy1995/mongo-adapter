package auth

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"os"
	"path/filepath"
)

// A SCRAM verifier cannot initiate a second login. Seal the credential at
// enrollment with a separate local key, independent of the HTTP bearer token.
// Publish a complete key exactly once, even if another process just created it.
func (s *Store) loadKey(create bool) error {
	if s.key != nil {
		return nil
	}
	path := s.path + ".key"
	info, err := os.Lstat(path)
	if os.IsNotExist(err) && create {
		dir := filepath.Dir(path)
		if os.MkdirAll(dir, 0700) != nil {
			return ErrStore
		}
		f, err := os.CreateTemp(dir, ".key-*")
		if err != nil {
			return ErrStore
		}
		defer os.Remove(f.Name())
		var key [32]byte
		rand.Read(key[:])
		_, err = f.Write(key[:])
		clear(key[:])
		if err == nil {
			err = f.Sync()
		}
		if f.Close() != nil || err != nil {
			return ErrStore
		}
		if err := os.Link(f.Name(), path); err != nil && !os.IsExist(err) {
			return ErrStore
		}
		return s.loadKey(false)
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() != 32 {
		return ErrStore
	}
	key, err := os.ReadFile(path)
	defer clear(key)
	if err != nil || len(key) != 32 {
		return ErrStore
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return ErrStore
	}
	s.key, err = cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return ErrStore
	}
	return nil
}

// Bind each ciphertext to the exact enrollment, including the verifier salt.
func (a Account) binding() []byte {
	a.Sealed = nil
	data, _ := json.Marshal(a)
	return data
}

func (s *Store) seal(a *Account, password string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.loadKey(true); err != nil {
		return err
	}
	plain := []byte(password)
	defer clear(plain)
	a.Sealed = s.key.Seal(nil, nil, plain, a.binding())
	return nil
}

// Credential returns only the current enrollment's credential.
func (s *Store) Credential(a *Account) (string, error) {
	if !s.Active(a) || len(a.Sealed) == 0 {
		return "", ErrLogin
	}
	plain, err := s.key.Open(nil, nil, a.Sealed, a.binding())
	defer clear(plain)
	if err != nil || len(plain) == 0 {
		return "", ErrLogin
	}
	return string(plain), nil
}
