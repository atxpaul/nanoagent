// Package store keeps tool settings, secrets included, in one file encrypted
// with AES-256-GCM. The key comes from the environment, never from the file.
package store

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
)

const aad = "nanoagent-store-v1"

type Store struct {
	mu   sync.Mutex
	path string
	aead cipher.AEAD
	data map[string]string
}

type envelope struct {
	Version    int    `json:"v"`
	Nonce      []byte `json:"nonce"`
	Ciphertext []byte `json:"ct"`
}

// ParseKey decodes a base64 key of exactly 32 bytes.
func ParseKey(s string) ([]byte, error) {
	k, err := base64.StdEncoding.DecodeString(s)
	if err != nil || len(k) != 32 {
		return nil, errors.New("store key must be 32 random bytes in base64")
	}
	return k, nil
}

func Open(path string, key []byte) (*Store, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	s := &Store{path: path, aead: aead, data: map[string]string{}}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	var e envelope
	if err := json.Unmarshal(b, &e); err != nil || e.Version != 1 {
		return nil, errors.New("store: unreadable file")
	}
	plain, err := aead.Open(nil, e.Nonce, e.Ciphertext, []byte(aad))
	if err != nil {
		// Never start empty over existing data: a later save would destroy it.
		return nil, errors.New("store: wrong key or damaged file")
	}
	if err := json.Unmarshal(plain, &s.data); err != nil {
		return nil, errors.New("store: unreadable content")
	}
	return s, nil
}

func (s *Store) Get(key string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.data[key]
	return v, ok
}

func (s *Store) Keys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Sorted(maps.Keys(s.data))
}

func (s *Store) Set(key, value string) error {
	return s.change(func(m map[string]string) { m[key] = value })
}

func (s *Store) Delete(key string) error {
	return s.change(func(m map[string]string) { delete(m, key) })
}

// change applies f to a copy and keeps it only if the file was written.
func (s *Store) change(f func(map[string]string)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := maps.Clone(s.data)
	f(next)
	if err := s.save(next); err != nil {
		return err
	}
	s.data = next
	return nil
}

func (s *Store) save(m map[string]string) error {
	plain, err := json.Marshal(m)
	if err != nil {
		return err
	}
	nonce := make([]byte, s.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return err
	}
	b, err := json.Marshal(envelope{1, nonce, s.aead.Seal(nil, nonce, plain, []byte(aad))})
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".store-*")
	if err != nil {
		return fmt.Errorf("store: %w", err)
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err == nil {
		if _, err = tmp.Write(b); err == nil {
			err = tmp.Sync()
		}
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("store: %w", err)
	}
	if err := os.Rename(tmp.Name(), s.path); err != nil {
		return fmt.Errorf("store: %w", err)
	}
	return nil
}
