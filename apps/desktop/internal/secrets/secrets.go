package secrets

import (
	"errors"
	"fmt"
	"strings"

	"github.com/egoist/mygo"
)

// EnvDevSecretsFile is the opt-in environment variable recognized ONLY in non-production
// builds compiled with `-tags postperch_dev`. Default production builds never read or
// write this file even when the environment variable is present.
const EnvDevSecretsFile = "POSTPERCH_DEV_SECRETS_FILE"

// MaxSecretSize matches mygo.MaxSecretSize so Keychain and dev-file backends enforce identical bounds.
const MaxSecretSize = mygo.MaxSecretSize

const maxSecretKeyLen = 256

// Mode identifies the active secret storage backend.
type Mode string

const (
	ModeKeychain Mode = "keychain"
	ModeDevFile  Mode = "dev_file"
)

var (
	// ErrSecretNotFound matches mygo.ErrSecretNotFound so callers can check either sentinel.
	ErrSecretNotFound     = mygo.ErrSecretNotFound
	ErrInvalidKey         = errors.New("secrets: invalid key")
	ErrSecretTooLarge     = errors.New("secrets: secret exceeds MaxSecretSize")
	ErrDevSecretsRejected = errors.New("secrets: dev secrets file rejected")
)

// KeychainBackend abstracts system credential storage (mygo.Secrets in production) for testing.
type KeychainBackend interface {
	Get(key string) ([]byte, error)
	Set(key string, value []byte) error
	Delete(key string) error
}

// SecretsStore is the desktop credential store interface.
type SecretsStore interface {
	Get(key string) ([]byte, error)
	Set(key string, value []byte) error
	Delete(key string) error
	Mode() Mode
}

// Options configures NewStore.
type Options struct {
	// Keychain overrides the default mygo.Secrets KeychainBackend (primarily for tests).
	Keychain KeychainBackend
	// Service optionally overrides the Keychain service name when using MyGoKeychainBackend.
	Service string
	// DevFilePath explicitly selects the dev secrets file path. Recognized ONLY in builds
	// compiled with `-tags postperch_dev`; completely ignored in default production builds.
	DevFilePath string
}

// MyGoKeychainBackend stores secrets in the OS credential store via mygo.Secrets.
type MyGoKeychainBackend struct {
	mod     mygo.SecretsModule
	service string
}

// NewMyGoKeychainBackend constructs a KeychainBackend backed by mygo.Secrets.
// When service is empty, mygo.Secrets automatically scopes secrets to the app bundle identifier.
func NewMyGoKeychainBackend(service string) *MyGoKeychainBackend {
	mod := mygo.Secrets
	trimmed := strings.TrimSpace(service)
	if trimmed != "" {
		mod = mygo.Secrets.Service(trimmed)
	}
	return &MyGoKeychainBackend{mod: mod, service: trimmed}
}

// Service returns the explicit Keychain service namespace (empty when using the default app bundle ID).
func (b *MyGoKeychainBackend) Service() string {
	if b == nil {
		return ""
	}
	return b.service
}

// KeychainService returns the explicit Keychain service namespace configured on store,
// or empty string when using the default bundle identifier or a non-MyGo backend.
func KeychainService(store SecretsStore) string {
	ks, ok := store.(*keychainStore)
	if !ok || ks == nil {
		return ""
	}
	if mb, ok := ks.backend.(*MyGoKeychainBackend); ok {
		return mb.Service()
	}
	return ""
}

func (b *MyGoKeychainBackend) Get(key string) ([]byte, error) {
	return b.mod.Get(key)
}

func (b *MyGoKeychainBackend) Set(key string, value []byte) error {
	return b.mod.Set(key, value)
}

func (b *MyGoKeychainBackend) Delete(key string) error {
	return b.mod.Delete(key)
}

type keychainStore struct {
	backend KeychainBackend
}

func resolveKeychainBackend(opts Options) KeychainBackend {
	if opts.Keychain != nil {
		return opts.Keychain
	}
	return NewMyGoKeychainBackend(opts.Service)
}

func (s *keychainStore) Mode() Mode {
	return ModeKeychain
}

func (s *keychainStore) Get(key string) ([]byte, error) {
	if err := validateKey(key); err != nil {
		return nil, err
	}
	v, err := s.backend.Get(key)
	if err != nil {
		return nil, err
	}
	return cloneBytes(v), nil
}

func (s *keychainStore) Set(key string, value []byte) error {
	if err := validateKey(key); err != nil {
		return err
	}
	if len(value) > MaxSecretSize {
		return fmt.Errorf("%w: %d bytes > %d", ErrSecretTooLarge, len(value), MaxSecretSize)
	}
	return s.backend.Set(key, cloneBytes(value))
}

func (s *keychainStore) Delete(key string) error {
	if err := validateKey(key); err != nil {
		return err
	}
	return s.backend.Delete(key)
}

func validateKey(key string) error {
	switch {
	case key == "":
		return fmt.Errorf("%w: empty key", ErrInvalidKey)
	case len(key) > maxSecretKeyLen:
		return fmt.Errorf("%w: key length %d exceeds %d", ErrInvalidKey, len(key), maxSecretKeyLen)
	case strings.ContainsRune(key, 0):
		return fmt.Errorf("%w: key contains NUL", ErrInvalidKey)
	default:
		return nil
	}
}

func cloneBytes(in []byte) []byte {
	if in == nil {
		return nil
	}
	out := make([]byte, len(in))
	copy(out, in)
	return out
}
