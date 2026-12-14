//go:build postperch_dev

package secrets

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

type failingKeychain struct {
	err error
}

func (f *failingKeychain) Get(string) ([]byte, error) { return nil, f.err }
func (f *failingKeychain) Set(string, []byte) error   { return f.err }
func (f *failingKeychain) Delete(string) error        { return f.err }

func TestDevBuildWithoutEnvUsesKeychainAndNeverDegradesSilently(t *testing.T) {
	t.Setenv(EnvDevSecretsFile, "")

	wantErr := errors.New("keychain unavailable")
	store, err := NewStore(Options{Keychain: &failingKeychain{err: wantErr}})
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}
	if store.Mode() != ModeKeychain {
		t.Fatalf("store.Mode() = %q, want %q", store.Mode(), ModeKeychain)
	}
	if _, err := store.Get("token"); !errors.Is(err, wantErr) {
		t.Fatalf("Get err = %v, want %v (must not silently fall back to file)", err, wantErr)
	}
	if err := store.Set("token", []byte("abc")); !errors.Is(err, wantErr) {
		t.Fatalf("Set err = %v, want %v (must not silently fall back to file)", err, wantErr)
	}
	if err := store.Delete("token"); !errors.Is(err, wantErr) {
		t.Fatalf("Delete err = %v, want %v", err, wantErr)
	}
}

func TestDevBuildRejectsSymlinkDirectoryAndLoosePermissions(t *testing.T) {
	dir := t.TempDir()

	// 1. Directory path rejected.
	t.Setenv(EnvDevSecretsFile, dir)
	if _, err := NewStore(Options{}); !errors.Is(err, ErrDevSecretsRejected) {
		t.Fatalf("expected ErrDevSecretsRejected for directory, got %v", err)
	}

	// 2. Symlink path rejected.
	realFile := filepath.Join(dir, "real.json")
	if err := os.WriteFile(realFile, []byte("{}\n"), 0o600); err != nil {
		t.Fatalf("write real file: %v", err)
	}
	symlinkPath := filepath.Join(dir, "link.json")
	if err := os.Symlink(realFile, symlinkPath); err != nil {
		t.Fatalf("create symlink: %v", err)
	}
	t.Setenv(EnvDevSecretsFile, symlinkPath)
	if _, err := NewStore(Options{}); !errors.Is(err, ErrDevSecretsRejected) {
		t.Fatalf("expected ErrDevSecretsRejected for symlink, got %v", err)
	}

	danglingLink := filepath.Join(dir, "dangling.json")
	if err := os.Symlink(filepath.Join(dir, "nonexistent.json"), danglingLink); err != nil {
		t.Fatalf("create dangling symlink: %v", err)
	}
	t.Setenv(EnvDevSecretsFile, danglingLink)
	if _, err := NewStore(Options{}); !errors.Is(err, ErrDevSecretsRejected) {
		t.Fatalf("expected ErrDevSecretsRejected for dangling symlink, got %v", err)
	}

	// 3. Loose permissions (0644, 0640, 0604) rejected.
	for _, perm := range []os.FileMode{0o644, 0o640, 0o604} {
		looseFile := filepath.Join(dir, "loose.json")
		_ = os.Remove(looseFile)
		if err := os.WriteFile(looseFile, []byte("{}\n"), 0o600); err != nil {
			t.Fatalf("write loose file: %v", err)
		}
		if err := os.Chmod(looseFile, perm); err != nil {
			t.Fatalf("chmod %04o: %v", perm, err)
		}
		t.Setenv(EnvDevSecretsFile, looseFile)
		if _, err := NewStore(Options{}); !errors.Is(err, ErrDevSecretsRejected) {
			t.Fatalf("expected ErrDevSecretsRejected for mode %04o, got %v", perm, err)
		}
	}

	// 4. Re-validation catches permissions loosened after NewStore succeeded.
	validFile := filepath.Join(dir, "post-open.json")
	t.Setenv(EnvDevSecretsFile, validFile)
	store, err := NewStore(Options{})
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}
	if err := store.Set("k", []byte("v")); err != nil {
		t.Fatalf("Set failed: %v", err)
	}
	if err := os.Chmod(validFile, 0o644); err != nil {
		t.Fatalf("chmod 0644: %v", err)
	}
	if _, err := store.Get("k"); !errors.Is(err, ErrDevSecretsRejected) {
		t.Fatalf("expected ErrDevSecretsRejected after external chmod on Get, got %v", err)
	}
	if err := store.Set("k", []byte("v2")); !errors.Is(err, ErrDevSecretsRejected) {
		t.Fatalf("expected ErrDevSecretsRejected after external chmod on Set, got %v", err)
	}
}

func TestDevBuildFileStoreAtomic0600CRUD(t *testing.T) {
	dir := t.TempDir()
	secretsPath := filepath.Join(dir, "nested", "dev-secrets.json")
	t.Setenv(EnvDevSecretsFile, secretsPath)

	store, err := NewStore(Options{})
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}
	if store.Mode() != ModeDevFile {
		t.Fatalf("store.Mode() = %q, want %q", store.Mode(), ModeDevFile)
	}

	// Missing file returns ErrSecretNotFound without creating file.
	if _, err := store.Get("missing"); !errors.Is(err, ErrSecretNotFound) {
		t.Fatalf("Get missing err = %v, want ErrSecretNotFound", err)
	}
	if _, err := os.Lstat(secretsPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Get on missing file must not create file, lstat err = %v", err)
	}
	// Delete on missing file is idempotent.
	if err := store.Delete("missing"); err != nil {
		t.Fatalf("Delete on missing file failed: %v", err)
	}

	// Set creates file atomically with 0600 mode and preserves binary/UTF-8 bytes.
	secretVal := []byte("token-\x00-\xff-中文")
	if err := store.Set("plugin:github:pat", secretVal); err != nil {
		t.Fatalf("Set failed: %v", err)
	}
	info, err := os.Lstat(secretsPath)
	if err != nil {
		t.Fatalf("Lstat created file: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("created file perm = %04o, want 0600", info.Mode().Perm())
	}

	got, err := store.Get("plugin:github:pat")
	if err != nil {
		t.Fatalf("Get failed: %v", err)
	}
	if string(got) != string(secretVal) {
		t.Fatalf("Get = %q, want %q", got, secretVal)
	}

	// Overwrite and Delete.
	if err := store.Set("plugin:github:pat", []byte("rotated")); err != nil {
		t.Fatalf("Set overwrite failed: %v", err)
	}
	got, err = store.Get("plugin:github:pat")
	if err != nil || string(got) != "rotated" {
		t.Fatalf("Get after overwrite = (%q, %v), want (rotated, nil)", got, err)
	}
	if err := store.Delete("plugin:github:pat"); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}
	if _, err := store.Get("plugin:github:pat"); !errors.Is(err, ErrSecretNotFound) {
		t.Fatalf("Get after Delete err = %v, want ErrSecretNotFound", err)
	}
}
