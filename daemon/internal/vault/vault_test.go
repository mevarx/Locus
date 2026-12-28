package vault

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/crypto/chacha20poly1305"
)

func TestVaultRoundTripPermissionsAndTamperRejection(t *testing.T) {
	dir := t.TempDir()
	vPath := filepath.Join(dir, "vault.enc")
	kPath := filepath.Join(dir, "vault.key")

	v, err := Open(vPath, kPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	const secretVal = "ghp_super_secret_token_value_123"
	if err := v.Set("github_token", secretVal); err != nil {
		t.Fatalf("Set github_token: %v", err)
	}
	if err := v.Set("gmail_refresh_token", "1//refresh-xyz"); err != nil {
		t.Fatalf("Set gmail_refresh_token: %v", err)
	}

	// File permissions must be 0600 on POSIX platforms (Windows uses NTFS ACLs).
	if runtime.GOOS != "windows" {
		for _, p := range []string{vPath, kPath} {
			info, err := os.Stat(p)
			if err != nil {
				t.Fatalf("stat %s: %v", p, err)
			}
			if perm := info.Mode().Perm(); perm != 0o600 {
				t.Fatalf("expected 0600 on %s, got %o", p, perm)
			}
		}
	}

	// Ciphertext on disk must NOT contain plaintext secret.
	raw, err := os.ReadFile(vPath)
	if err != nil {
		t.Fatalf("read vault file: %v", err)
	}
	if strings.Contains(string(raw), secretVal) || strings.Contains(string(raw), "1//refresh-xyz") {
		t.Fatalf("plaintext secret leaked to vault file on disk")
	}

	// Reopen and verify persistence + ListNames.
	v2, err := Open(vPath, kPath)
	if err != nil {
		t.Fatalf("reopen Vault: %v", err)
	}
	got, err := v2.Get("github_token")
	if err != nil || got != secretVal {
		t.Fatalf("expected %q, got %q err=%v", secretVal, got, err)
	}
	names := v2.ListNames()
	if len(names) != 2 || names[0] != "github_token" || names[1] != "gmail_refresh_token" {
		t.Fatalf("unexpected names: %v", names)
	}

	// Wrong key must fail decryption.
	wrongKey := make([]byte, chacha20poly1305.KeySize)
	_, _ = rand.Read(wrongKey)
	vw, err := OpenWithKey(vPath, wrongKey)
	if err != nil {
		t.Fatalf("OpenWithKey: %v", err)
	}
	if _, err := vw.Get("github_token"); err == nil {
		t.Fatalf("expected decryption failure with wrong key")
	}

	// AAD swap attack (moving ciphertext under a different key name) must fail decryption.
	var vf vaultFile
	if err := json.Unmarshal(raw, &vf); err != nil {
		t.Fatalf("unmarshal vaultFile: %v", err)
	}
	vf.Entries["swapped_key"] = vf.Entries["github_token"]
	swappedRaw, _ := json.Marshal(vf)
	if err := os.WriteFile(vPath, swappedRaw, 0o600); err != nil {
		t.Fatalf("write swapped vault: %v", err)
	}
	v3, err := Open(vPath, kPath)
	if err != nil {
		t.Fatalf("open swapped vault: %v", err)
	}
	if _, err := v3.Get("swapped_key"); err == nil {
		t.Fatalf("expected AAD mismatch failure when entry is renamed")
	}

	// Delete removes entry.
	if err := v3.Delete("gmail_refresh_token"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := v3.Get("gmail_refresh_token"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}
}

func TestVaultEnvKeyOverride(t *testing.T) {
	key := make([]byte, chacha20poly1305.KeySize)
	_, _ = rand.Read(key)
	t.Setenv(KeyEnvVar, base64.StdEncoding.EncodeToString(key))

	dir := t.TempDir()
	vPath := filepath.Join(dir, "vault.enc")
	kPath := filepath.Join(dir, "should-not-exist.key")
	v, err := Open(vPath, kPath)
	if err != nil {
		t.Fatalf("Open with env key: %v", err)
	}
	if err := v.Set("k", "v"); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if _, err := os.Stat(kPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected keyfile not to be created when %s is set", KeyEnvVar)
	}
	got, err := v.Get("k")
	if err != nil || got != "v" {
		t.Fatalf("expected v, got %q err=%v", got, err)
	}
}
