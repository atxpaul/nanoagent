package store

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"
)

func key(t *testing.T) []byte {
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		t.Fatal(err)
	}
	return k
}

func TestRoundTripAndEncryption(t *testing.T) {
	p := filepath.Join(t.TempDir(), "store.enc")
	k := key(t)
	s, err := Open(p, k)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Set("proxmox.token_secret", "VERY-SECRET-VALUE"); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(p)
	if bytes.Contains(raw, []byte("VERY-SECRET")) || bytes.Contains(raw, []byte("proxmox")) {
		t.Fatal("plaintext on disk")
	}
	s2, err := Open(p, k)
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := s2.Get("proxmox.token_secret"); !ok || v != "VERY-SECRET-VALUE" {
		t.Fatal(v)
	}
	if err := s2.Delete("proxmox.token_secret"); err != nil || len(s2.Keys()) != 0 {
		t.Fatal(err)
	}
}

func TestWrongKeyOrTamperingRefuses(t *testing.T) {
	p := filepath.Join(t.TempDir(), "store.enc")
	k := key(t)
	s, _ := Open(p, k)
	_ = s.Set("a", "b")
	if _, err := Open(p, key(t)); err == nil {
		t.Fatal("opened with the wrong key")
	}
	raw, _ := os.ReadFile(p)
	raw[len(raw)-5] ^= 1
	_ = os.WriteFile(p, raw, 0o600)
	if _, err := Open(p, k); err == nil {
		t.Fatal("opened a tampered file")
	}
}

func TestFailedSaveKeepsState(t *testing.T) {
	s, _ := Open(filepath.Join(t.TempDir(), "missing-dir", "store.enc"), key(t))
	if err := s.Set("a", "b"); err == nil {
		t.Fatal("save into a missing directory succeeded")
	}
	if _, ok := s.Get("a"); ok {
		t.Fatal("unsaved value kept")
	}
}

func TestParseKey(t *testing.T) {
	if _, err := ParseKey(base64.StdEncoding.EncodeToString(make([]byte, 32))); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "short", base64.StdEncoding.EncodeToString(make([]byte, 16))} {
		if _, err := ParseKey(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
