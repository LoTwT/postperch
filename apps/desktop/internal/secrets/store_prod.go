//go:build !postperch_dev

package secrets

// NewStore creates the production SecretsStore.
// Production builds compile out all dev-file secret code and unconditionally use the
// Keychain backend, ignoring POSTPERCH_DEV_SECRETS_FILE and Options.DevFilePath.
func NewStore(opts Options) (SecretsStore, error) {
	return &keychainStore{backend: resolveKeychainBackend(opts)}, nil
}
