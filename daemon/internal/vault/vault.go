package vault

import (
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"golang.org/x/crypto/chacha20poly1305"
)

const (
	vaultVersion = 1
	KeyEnvVar    = "LOCUS_VAULT_KEY"
)

var (
	ErrNotFound = errors.New("vault: secret not found")
	ErrBadKey   = errors.New("vault: invalid master key (expected 32-byte key)")
)

type encryptedEntry struct {
	Nonce      string `json:"nonce"`
	Ciphertext string `json:"ciphertext"`
}

type vaultFile struct {
	Version int                       `json:"version"`
	Entries map[string]encryptedEntry `json:"entries"`
}

// Vault is a local encrypted credential store using XChaCha20-Poly1305.
// Each secret is sealed with a fresh 24-byte random nonce and its entry name as AAD.
// Raw secret values are only accessible inside locusd and must never be logged.
type Vault struct {
	mu      sync.RWMutex
	path    string
	aead    cipher.AEAD
	entries map[string]encryptedEntry
}

// Open opens or initializes a Vault at vaultPath using either LOCUS_VAULT_KEY
// (base64-encoded 32 bytes) or a mode-0600 master key file at keyPath.
// If keyPath is empty, it defaults to vaultPath+".key".
func Open(vaultPath, keyPath string) (*Vault, error) {
	if strings.TrimSpace(vaultPath) == "" {
		return nil, errors.New("vault: path is required")
	}
	absVault, err := filepath.Abs(vaultPath)
	if err != nil {
		return nil, fmt.Errorf("vault: abs path: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(absVault), 0o700); err != nil {
		return nil, fmt.Errorf("vault: mkdir: %w", err)
	}
	if strings.TrimSpace(keyPath) == "" {
		keyPath = absVault + ".key"
	}

	key, err := loadOrCreateKey(keyPath)
	if err != nil {
		return nil, err
	}
	return OpenWithKey(absVault, key)
}

// OpenWithKey opens or initializes a Vault using an explicit 32-byte master key.
func OpenWithKey(vaultPath string, key []byte) (*Vault, error) {
	if len(key) != chacha20poly1305.KeySize {
		return nil, ErrBadKey
	}
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return nil, fmt.Errorf("vault: init xchacha20poly1305: %w", err)
	}
	absVault, err := filepath.Abs(vaultPath)
	if err != nil {
		return nil, fmt.Errorf("vault: abs path: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(absVault), 0o700); err != nil {
		return nil, fmt.Errorf("vault: mkdir: %w", err)
	}

	v := &Vault{
		path:    absVault,
		aead:    aead,
		entries: make(map[string]encryptedEntry),
	}
	if data, err := os.ReadFile(absVault); err == nil {
		var vf vaultFile
		if err := json.Unmarshal(data, &vf); err != nil {
			return nil, fmt.Errorf("vault: parse file: %w", err)
		}
		if vf.Entries != nil {
			v.entries = vf.Entries
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("vault: read file: %w", err)
	}
	return v, nil
}

func loadOrCreateKey(keyPath string) ([]byte, error) {
	if envKey := strings.TrimSpace(os.Getenv(KeyEnvVar)); envKey != "" {
		key, err := base64.StdEncoding.DecodeString(envKey)
		if err != nil || len(key) != chacha20poly1305.KeySize {
			return nil, fmt.Errorf("%s must be base64-encoded 32 bytes: %w", KeyEnvVar, ErrBadKey)
		}
		return key, nil
	}

	if raw, err := os.ReadFile(keyPath); err == nil {
		key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
		if err != nil || len(key) != chacha20poly1305.KeySize {
			return nil, fmt.Errorf("vault: corrupt keyfile %s: %w", keyPath, ErrBadKey)
		}
		return key, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("vault: read keyfile: %w", err)
	}

	if err := os.MkdirAll(filepath.Dir(keyPath), 0o700); err != nil {
		return nil, fmt.Errorf("vault: mkdir key dir: %w", err)
	}
	key := make([]byte, chacha20poly1305.KeySize)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("vault: generate key: %w", err)
	}
	encoded := base64.StdEncoding.EncodeToString(key) + "\n"
	if err := atomicWriteFile(keyPath, []byte(encoded), 0o600); err != nil {
		return nil, fmt.Errorf("vault: write keyfile: %w", err)
	}
	return key, nil
}

func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".locus-vault-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func (v *Vault) saveLocked() error {
	vf := vaultFile{
		Version: vaultVersion,
		Entries: v.entries,
	}
	raw, err := json.MarshalIndent(vf, "", "  ")
	if err != nil {
		return fmt.Errorf("vault: marshal: %w", err)
	}
	return atomicWriteFile(v.path, raw, 0o600)
}

func (v *Vault) Set(name, value string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return errors.New("vault: secret name is required")
	}
	nonce := make([]byte, v.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return fmt.Errorf("vault: generate nonce: %w", err)
	}
	ct := v.aead.Seal(nil, nonce, []byte(value), []byte(name))

	v.mu.Lock()
	defer v.mu.Unlock()
	prev, hadPrev := v.entries[name]
	v.entries[name] = encryptedEntry{
		Nonce:      base64.StdEncoding.EncodeToString(nonce),
		Ciphertext: base64.StdEncoding.EncodeToString(ct),
	}
	if err := v.saveLocked(); err != nil {
		if hadPrev {
			v.entries[name] = prev
		} else {
			delete(v.entries, name)
		}
		return err
	}
	return nil
}

func (v *Vault) Get(name string) (string, error) {
	name = strings.TrimSpace(name)
	v.mu.RLock()
	entry, ok := v.entries[name]
	v.mu.RUnlock()
	if !ok {
		return "", ErrNotFound
	}
	nonce, err := base64.StdEncoding.DecodeString(entry.Nonce)
	if err != nil || len(nonce) != v.aead.NonceSize() {
		return "", fmt.Errorf("vault: corrupt nonce for %q", name)
	}
	ct, err := base64.StdEncoding.DecodeString(entry.Ciphertext)
	if err != nil {
		return "", fmt.Errorf("vault: corrupt ciphertext for %q", name)
	}
	plain, err := v.aead.Open(nil, nonce, ct, []byte(name))
	if err != nil {
		return "", fmt.Errorf("vault: decrypt %q failed: %w", name, err)
	}
	return string(plain), nil
}

func (v *Vault) Delete(name string) error {
	name = strings.TrimSpace(name)
	v.mu.Lock()
	defer v.mu.Unlock()
	prev, ok := v.entries[name]
	if !ok {
		return ErrNotFound
	}
	delete(v.entries, name)
	if err := v.saveLocked(); err != nil {
		v.entries[name] = prev
		return err
	}
	return nil
}

// ListNames returns sorted secret keys without ever exposing plaintext values.
func (v *Vault) ListNames() []string {
	v.mu.RLock()
	defer v.mu.RUnlock()
	names := make([]string, 0, len(v.entries))
	for k := range v.entries {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}
