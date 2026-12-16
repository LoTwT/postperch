package application

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/LoTwT/postperch/apps/desktop/internal/buildinfo"
	"github.com/egoist/mygo"
)

const (
	// EnvDataDir overrides the default Desktop data directory for isolated runs.
	// Custom directories are strictly validated and assigned isolated Keychain
	// and single-instance namespaces so they never touch production or dev state.
	EnvDataDir = "POSTPERCH_DATA_DIR"

	databaseFileName = "postperch.sqlite"
	lockFileName     = "instance.lock"
)

// ErrInvalidDataDir indicates a custom data directory failed path, symlink,
// permission, or dev/production isolation checks.
var ErrInvalidDataDir = errors.New("application: invalid custom data directory")

// DataPaths holds the isolated filesystem locations and derived namespaces owned
// exclusively by PostPerch Desktop. Desktop never reads, migrates, or writes
// legacy TypeScript CLI SQLite databases.
type DataPaths struct {
	DataDir               string
	DBPath                string
	LockPath              string
	PluginCatalogDir      string
	IsDev                 bool
	IsIsolated            bool
	KeychainService       string
	SingleInstanceAppName string
}

// PathOptions configures desktop data directory resolution.
type PathOptions struct {
	// DataDir overrides automatic directory resolution (for tests or isolated runs).
	DataDir string
	// IsDev overrides automatic dev/production runtime detection when non-nil.
	IsDev *bool
	// IsDevBuild overrides compile-time buildinfo.IsDevBuild() detection when non-nil (for tests).
	IsDevBuild *bool
	// UserDataDir overrides mygo.App.Path(mygo.PathUserData) for packaged apps.
	UserDataDir func() (string, error)
	// AppDataDir overrides mygo.App.Path(mygo.PathAppData) for unbundled runs and default path checks.
	AppDataDir func() (string, error)
	// IsPackaged overrides mygo.App.IsPackaged for tests.
	IsPackaged func() bool
}

// ResolveDataPaths resolves, validates, and creates the isolated Desktop data directory.
func ResolveDataPaths(opts PathOptions) (DataPaths, error) {
	isDevBuild := buildinfo.IsDevBuild()
	if opts.IsDevBuild != nil {
		isDevBuild = *opts.IsDevBuild
	}
	isDev := isDevBuild || mygo.IsDev()
	if opts.IsDev != nil {
		isDev = isDevBuild || *opts.IsDev
	}

	var (
		dataDir               string
		isIsolated            bool
		keychainService       string
		singleInstanceAppName string
	)

	if trimmed := strings.TrimSpace(opts.DataDir); trimmed != "" {
		validated, err := validateCustomDataDir(trimmed)
		if err != nil {
			return DataPaths{}, err
		}

		defaultProdDirs, defaultDevDirs := resolveDefaultModeDirs(opts)
		if isDev {
			for _, prodDir := range defaultProdDirs {
				if isSameOrSubpath(validated, prodDir) {
					return DataPaths{}, fmt.Errorf("%w: dev build must not use production data directory %q", ErrInvalidDataDir, prodDir)
				}
			}
		} else {
			for _, devDir := range defaultDevDirs {
				if isSameOrSubpath(validated, devDir) {
					return DataPaths{}, fmt.Errorf("%w: production build must not use dev data directory %q", ErrInvalidDataDir, devDir)
				}
			}
		}

		dataDir = validated

		activeDefaults := defaultProdDirs
		if isDev {
			activeDefaults = defaultDevDirs
		}
		matchesDefault := false
		for _, defDir := range activeDefaults {
			if isSamePath(validated, defDir) {
				matchesDefault = true
				break
			}
		}
		if !matchesDefault {
			isIsolated = true
			keychainService, singleInstanceAppName = deriveIsolatedNamespaces(validated, isDev)
		}
	} else {
		isPackaged := opts.IsPackaged
		if isPackaged == nil {
			isPackaged = mygo.App.IsPackaged
		}
		if isPackaged() {
			userDataDir := opts.UserDataDir
			if userDataDir == nil {
				userDataDir = func() (string, error) {
					return mygo.App.Path(mygo.PathUserData)
				}
			}
			dir, err := userDataDir()
			if err != nil {
				return DataPaths{}, fmt.Errorf("application: resolve packaged user data dir: %w", err)
			}
			dataDir = isolatePackagedDataDir(filepath.Clean(dir), isDev)
		} else {
			appDataDir := opts.AppDataDir
			if appDataDir == nil {
				appDataDir = func() (string, error) {
					return mygo.App.Path(mygo.PathAppData)
				}
			}
			base, err := appDataDir()
			if err != nil {
				return DataPaths{}, fmt.Errorf("application: resolve app data dir: %w", err)
			}
			folder := buildinfo.ProductionAppName
			if isDev {
				folder = buildinfo.DevAppName
			}
			dataDir = filepath.Join(filepath.Clean(base), folder)
		}
	}

	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return DataPaths{}, fmt.Errorf("application: create data dir %q: %w", dataDir, err)
	}

	return DataPaths{
		DataDir:               dataDir,
		DBPath:                filepath.Join(dataDir, databaseFileName),
		LockPath:              filepath.Join(dataDir, lockFileName),
		PluginCatalogDir:      filepath.Join(dataDir, "plugins", "catalog"),
		IsDev:                 isDev,
		IsIsolated:            isIsolated,
		KeychainService:       keychainService,
		SingleInstanceAppName: singleInstanceAppName,
	}, nil
}

// validateCustomDataDir enforces R1 security invariants for custom POSTPERCH_DATA_DIR paths:
//   - must be an absolute path without NUL bytes;
//   - neither the target nor any existing ancestor may be a symlink (except macOS SIP-protected
//     root OS firmlinks /tmp -> private/tmp and /var -> private/var, which are canonicalized);
//   - if the directory already exists, it must be a directory and must not be group/world writable
//     (mode & 0o022 == 0).
func validateCustomDataDir(raw string) (string, error) {
	if raw == "" {
		return "", fmt.Errorf("%w: empty path", ErrInvalidDataDir)
	}
	if strings.ContainsRune(raw, 0) {
		return "", fmt.Errorf("%w: path contains NUL", ErrInvalidDataDir)
	}
	if !filepath.IsAbs(raw) {
		return "", fmt.Errorf("%w: path %q must be absolute", ErrInvalidDataDir, raw)
	}

	clean := filepath.Clean(raw)
	if clean == string(os.PathSeparator) {
		return "", fmt.Errorf("%w: root directory %q is forbidden", ErrInvalidDataDir, clean)
	}

	// Split clean path into components and inspect every existing prefix with os.Lstat.
	trimmed := strings.TrimPrefix(clean, string(os.PathSeparator))
	parts := strings.Split(trimmed, string(os.PathSeparator))
	cur := string(os.PathSeparator)

	for i, part := range parts {
		if part == "" {
			continue
		}
		next := filepath.Join(cur, part)
		info, err := os.Lstat(next)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				// Remaining tail components do not exist yet and will be created with 0700.
				cur = filepath.Join(append([]string{cur}, parts[i:]...)...)
				return filepath.Clean(cur), nil
			}
			return "", fmt.Errorf("%w: lstat %q: %v", ErrInvalidDataDir, next, err)
		}

		isTarget := (i == len(parts)-1)
		if info.Mode()&os.ModeSymlink != 0 {
			canonical, ok := allowDarwinSystemRootSymlink(next)
			if !ok || isTarget {
				return "", fmt.Errorf("%w: symlink %q is forbidden", ErrInvalidDataDir, next)
			}
			next = canonical
			info, err = os.Lstat(next)
			if err != nil {
				return "", fmt.Errorf("%w: lstat %q: %v", ErrInvalidDataDir, next, err)
			}
			if info.Mode()&os.ModeSymlink != 0 {
				return "", fmt.Errorf("%w: symlink %q is forbidden", ErrInvalidDataDir, next)
			}
		}

		if !info.IsDir() {
			return "", fmt.Errorf("%w: %q exists and is not a directory", ErrInvalidDataDir, next)
		}

		if isTarget {
			if perm := info.Mode().Perm(); perm&0o022 != 0 {
				return "", fmt.Errorf("%w: permissions %04o on %q must not be group or world writable", ErrInvalidDataDir, perm, next)
			}
		}

		cur = next
	}

	return filepath.Clean(cur), nil
}

// allowDarwinSystemRootSymlink recognizes only Apple's SIP-protected root-level OS symlinks
// (/tmp -> private/tmp and /var -> private/var) so standard macOS temp paths remain usable
// while every user-created symlink in the target or any ancestor is still rejected.
func allowDarwinSystemRootSymlink(path string) (string, bool) {
	if runtime.GOOS != "darwin" {
		return "", false
	}
	if path != "/tmp" && path != "/var" {
		return "", false
	}
	target, err := os.Readlink(path)
	if err != nil {
		return "", false
	}
	if path == "/tmp" && target == "private/tmp" {
		return "/private/tmp", true
	}
	if path == "/var" && target == "private/var" {
		return "/private/var", true
	}
	return "", false
}

func canonicalizeComparablePath(p string) string {
	clean := filepath.Clean(strings.TrimSpace(p))
	if runtime.GOOS == "darwin" {
		switch {
		case clean == "/tmp":
			return "/private/tmp"
		case strings.HasPrefix(clean, "/tmp/"):
			return "/private" + clean
		case clean == "/var":
			return "/private/var"
		case strings.HasPrefix(clean, "/var/"):
			return "/private" + clean
		}
	}
	return clean
}

func resolveDefaultModeDirs(opts PathOptions) (prodDirs, devDirs []string) {
	appDataFn := opts.AppDataDir
	if appDataFn == nil {
		// Use PathAppData (non-creating os.UserConfigDir) rather than PathUserData
		// so validating a custom POSTPERCH_DATA_DIR never creates the default dir on disk.
		appDataFn = func() (string, error) {
			return mygo.App.Path(mygo.PathAppData)
		}
	}
	if base, err := appDataFn(); err == nil && strings.TrimSpace(base) != "" {
		baseClean := canonicalizeComparablePath(base)
		prodDirs = append(prodDirs, filepath.Join(baseClean, buildinfo.ProductionAppName))
		devDirs = append(devDirs, filepath.Join(baseClean, buildinfo.DevAppName))
	}

	if opts.UserDataDir != nil {
		if udir, err := opts.UserDataDir(); err == nil && strings.TrimSpace(udir) != "" {
			uClean := canonicalizeComparablePath(udir)
			devVariant := isolatePackagedDataDir(uClean, true)
			if devVariant != uClean {
				prodDirs = append(prodDirs, uClean)
				devDirs = append(devDirs, devVariant)
			} else {
				devDirs = append(devDirs, uClean)
			}
		}
	}

	return prodDirs, devDirs
}

func isSamePath(a, b string) bool {
	ca := canonicalizeComparablePath(a)
	cb := canonicalizeComparablePath(b)
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

func isSameOrSubpath(candidate, base string) bool {
	if isSamePath(candidate, base) {
		return true
	}
	c := canonicalizeComparablePath(candidate)
	b := canonicalizeComparablePath(base)
	sep := string(os.PathSeparator)
	if !strings.HasSuffix(b, sep) {
		b += sep
	}
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		return strings.HasPrefix(strings.ToLower(c), strings.ToLower(b))
	}
	return strings.HasPrefix(c, b)
}

func deriveIsolatedNamespaces(canonicalDataDir string, isDev bool) (keychainService, singleInstanceAppName string) {
	sum := sha256.Sum256([]byte(canonicalDataDir))
	hash12 := hex.EncodeToString(sum[:])[:12]

	bundleID := buildinfo.ProductionBundleID
	appName := buildinfo.ProductionAppName
	if isDev {
		bundleID = buildinfo.DevBundleID
		appName = buildinfo.DevAppName
	}
	return bundleID + ".isolated." + hash12, appName + "-isolated-" + hash12
}

// isolatePackagedDataDir guarantees that a non-production or `-tags postperch_dev` packaged app
// never reuses the production data directory (e.g. "~/Library/Application Support/PostPerch").
func isolatePackagedDataDir(dir string, isDev bool) string {
	if !isDev {
		return dir
	}
	base := filepath.Base(dir)
	lower := strings.ToLower(base)
	if strings.HasSuffix(lower, " dev") || strings.HasSuffix(lower, "-dev") || strings.HasSuffix(lower, ".dev") {
		return dir
	}
	if base == buildinfo.ProductionAppName {
		return filepath.Join(filepath.Dir(dir), buildinfo.DevAppName)
	}
	return filepath.Join(filepath.Dir(dir), base+" Dev")
}
