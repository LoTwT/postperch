//go:build !postperch_dev

package secrets

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

type fakeKeychain struct {
	data   map[string][]byte
	getErr error
	setErr error
	gets   int
	sets   int
}

func (f *fakeKeychain) Get(key string) ([]byte, error) {
	f.gets++
	if f.getErr != nil {
		return nil, f.getErr
	}
	v, ok := f.data[key]
	if !ok {
		return nil, ErrSecretNotFound
	}
	return cloneBytes(v), nil
}

func (f *fakeKeychain) Set(key string, value []byte) error {
	f.sets++
	if f.setErr != nil {
		return f.setErr
	}
	if f.data == nil {
		f.data = make(map[string][]byte)
	}
	f.data[key] = cloneBytes(value)
	return nil
}

func (f *fakeKeychain) Delete(key string) error {
	delete(f.data, key)
	return nil
}

func TestProductionBuildIgnoresDevSecretsFileEnvAndAlwaysUsesKeychain(t *testing.T) {
	dir := t.TempDir()
	devFile := filepath.Join(dir, "dev-secrets.json")
	payload, err := json.Marshal(map[string]string{
		"mcp_token": base64.StdEncoding.EncodeToString([]byte("file-secret-must-never-be-read")),
	})
	if err != nil {
		t.Fatalf("marshal fixture: %v", err)
	}
	if err := os.WriteFile(devFile, payload, 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	// Set both env var and Options.DevFilePath; production build must ignore both.
	t.Setenv(EnvDevSecretsFile, devFile)

	kc := &fakeKeychain{
		data: map[string][]byte{
			"mcp_token": []byte("keychain-authoritative-secret"),
		},
	}
	store, err := NewStore(Options{
		Keychain:    kc,
		DevFilePath: devFile,
	})
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}
	if store.Mode() != ModeKeychain {
		t.Fatalf("store.Mode() = %q, want %q", store.Mode(), ModeKeychain)
	}

	got, err := store.Get("mcp_token")
	if err != nil {
		t.Fatalf("store.Get failed: %v", err)
	}
	if string(got) != "keychain-authoritative-secret" {
		t.Fatalf("got secret %q, want keychain value (must never read dev file)", string(got))
	}
	if kc.gets != 1 {
		t.Fatalf("expected keychain backend Get to be called once, got %d", kc.gets)
	}

	// Writing must go to keychain and never mutate the dev file on disk.
	if err := store.Set("api_key", []byte("keychain-written")); err != nil {
		t.Fatalf("store.Set failed: %v", err)
	}
	if string(kc.data["api_key"]) != "keychain-written" {
		t.Fatalf("expected keychain backend to receive write")
	}
	onDisk, err := os.ReadFile(devFile)
	if err != nil {
		t.Fatalf("read dev file: %v", err)
	}
	if string(onDisk) != string(payload) {
		t.Fatalf("production build unexpectedly modified dev secrets file on disk")
	}

	// Keychain failure must propagate explicitly without silent fallback to the dev file.
	kc.getErr = errors.New("keychain locked")
	if _, err := store.Get("mcp_token"); err == nil || err.Error() != "keychain locked" {
		t.Fatalf("expected explicit keychain error, got %v", err)
	}
}

func TestProductionBuildIsolatedKeychainServiceNamespaceAndIgnoresDevSecrets(t *testing.T) {
	t.Setenv(EnvDevSecretsFile, filepath.Join(t.TempDir(), "should-be-ignored.json"))

	defaultStore, err := NewStore(Options{})
	if err != nil {
		t.Fatalf("NewStore(default): %v", err)
	}
	if defaultStore.Mode() != ModeKeychain {
		t.Fatalf("defaultStore.Mode() = %q, want %q", defaultStore.Mode(), ModeKeychain)
	}
	if got := KeychainService(defaultStore); got != "" {
		t.Fatalf("default KeychainService = %q, want empty (default bundle ID)", got)
	}

	isolatedSvc := "me.eruoo.postperch.isolated.a1b2c3d4e5f6"
	isolatedStore, err := NewStore(Options{Service: isolatedSvc})
	if err != nil {
		t.Fatalf("NewStore(isolated): %v", err)
	}
	if isolatedStore.Mode() != ModeKeychain {
		t.Fatalf("isolatedStore.Mode() = %q, want %q", isolatedStore.Mode(), ModeKeychain)
	}
	if got := KeychainService(isolatedStore); got != isolatedSvc {
		t.Fatalf("isolated KeychainService = %q, want %q", got, isolatedSvc)
	}
}
