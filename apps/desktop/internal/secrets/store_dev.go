//go:build postperch_dev

package secrets

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// NewStore creates the SecretsStore for non-production builds (`-tags postperch_dev`).
// When neither Options.DevFilePath nor POSTPERCH_DEV_SECRETS_FILE is set, it uses the
// Keychain backend and never silently falls back to a file if Keychain fails.
func NewStore(opts Options) (SecretsStore, error) {
	devPath := strings.TrimSpace(opts.DevFilePath)
	if devPath == "" {
		devPath = strings.TrimSpace(os.Getenv(EnvDevSecretsFile))
	}
	if devPath == "" {
		return &keychainStore{backend: resolveKeychainBackend(opts)}, nil
	}
	if err := validateDevSecretsFilePath(devPath); err != nil {
		return nil, err
	}
	return &devFileStore{path: devPath}, nil
}

type devFileStore struct {
	mu   sync.Mutex
	path string
}

func (s *devFileStore) Mode() Mode {
	return ModeDevFile
}

func (s *devFileStore) Get(key string) ([]byte, error) {
	if err := validateKey(key); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	entries, exists, err := s.readEntriesLocked()
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, ErrSecretNotFound
	}
	encoded, ok := entries[key]
	if !ok {
		return nil, ErrSecretNotFound
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("secrets: decode dev secret %q: %w", key, err)
	}
	return raw, nil
}

func (s *devFileStore) Set(key string, value []byte) error {
	if err := validateKey(key); err != nil {
		return err
	}
	if len(value) > MaxSecretSize {
		return fmt.Errorf("%w: %d bytes > %d", ErrSecretTooLarge, len(value), MaxSecretSize)
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	entries, _, err := s.readEntriesLocked()
	if err != nil {
		return err
	}
	if entries == nil {
		entries = make(map[string]string)
	}
	entries[key] = base64.StdEncoding.EncodeToString(value)
	return s.writeEntriesAtomicallyLocked(entries)
}

func (s *devFileStore) Delete(key string) error {
	if err := validateKey(key); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	entries, exists, err := s.readEntriesLocked()
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}
	if _, ok := entries[key]; !ok {
		return nil
	}
	delete(entries, key)
	return s.writeEntriesAtomicallyLocked(entries)
}

func (s *devFileStore) readEntriesLocked() (map[string]string, bool, error) {
	if err := validateDevSecretsFilePath(s.path); err != nil {
		return nil, false, err
	}
	data, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("secrets: read dev file: %w", err)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return map[string]string{}, true, nil
	}
	var entries map[string]string
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, true, fmt.Errorf("secrets: parse dev file: %w", err)
	}
	if entries == nil {
		entries = map[string]string{}
	}
	return entries, true, nil
}

func (s *devFileStore) writeEntriesAtomicallyLocked(entries map[string]string) error {
	if err := validateDevSecretsFilePath(s.path); err != nil {
		return err
	}
	dir := filepath.Dir(s.path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("secrets: create dev file directory: %w", err)
		}
	}
	payload, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return fmt.Errorf("secrets: marshal dev file: %w", err)
	}
	payload = append(payload, '\n')

	tmp, err := os.CreateTemp(dir, ".postperch-dev-secrets-*.tmp")
	if err != nil {
		return fmt.Errorf("secrets: create temp dev file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanupTmp := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}

	if err := tmp.Chmod(0o600); err != nil {
		cleanupTmp()
		return fmt.Errorf("secrets: chmod temp dev file: %w", err)
	}
	if _, err := tmp.Write(payload); err != nil {
		cleanupTmp()
		return fmt.Errorf("secrets: write temp dev file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		cleanupTmp()
		return fmt.Errorf("secrets: sync temp dev file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("secrets: close temp dev file: %w", err)
	}

	// Re-verify the target path immediately before atomic replacement.
	if err := validateDevSecretsFilePath(s.path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, s.path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("secrets: replace dev file: %w", err)
	}
	return nil
}

func validateDevSecretsFilePath(path string) error {
	if path == "" {
		return fmt.Errorf("%w: empty path", ErrDevSecretsRejected)
	}
	if strings.ContainsRune(path, 0) {
		return fmt.Errorf("%w: path contains NUL", ErrDevSecretsRejected)
	}
	if strings.HasSuffix(path, string(os.PathSeparator)) {
		return fmt.Errorf("%w: path %q refers to a directory", ErrDevSecretsRejected, path)
	}

	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("%w: lstat %q: %v", ErrDevSecretsRejected, path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: symlink %q is forbidden", ErrDevSecretsRejected, path)
	}
	if info.IsDir() {
		return fmt.Errorf("%w: directory %q is forbidden", ErrDevSecretsRejected, path)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%w: non-regular file %q is forbidden", ErrDevSecretsRejected, path)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		return fmt.Errorf("%w: permissions %04o on %q are looser than 0600", ErrDevSecretsRejected, perm, path)
	}
	return nil
}
