package application

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/LoTwT/postperch/apps/desktop/internal/buildinfo"
	"github.com/egoist/mygo"
)

const (
	databaseFileName = "postperch.sqlite"
	lockFileName     = "instance.lock"
)

// DataPaths holds the isolated filesystem locations owned exclusively by PostPerch Desktop.
// Desktop never reads, migrates, or writes legacy TypeScript CLI SQLite databases.
type DataPaths struct {
	DataDir  string
	DBPath   string
	LockPath string
	IsDev    bool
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
	// AppDataDir overrides mygo.App.Path(mygo.PathAppData) for unbundled runs.
	AppDataDir func() (string, error)
	// IsPackaged overrides mygo.App.IsPackaged for tests.
	IsPackaged func() bool
}

// ResolveDataPaths resolves and creates the isolated Desktop data directory.
func ResolveDataPaths(opts PathOptions) (DataPaths, error) {
	isDevBuild := buildinfo.IsDevBuild()
	if opts.IsDevBuild != nil {
		isDevBuild = *opts.IsDevBuild
	}
	isDev := isDevBuild || mygo.IsDev()
	if opts.IsDev != nil {
		isDev = isDevBuild || *opts.IsDev
	}

	var dataDir string
	if trimmed := strings.TrimSpace(opts.DataDir); trimmed != "" {
		dataDir = filepath.Clean(trimmed)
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
		DataDir:  dataDir,
		DBPath:   filepath.Join(dataDir, databaseFileName),
		LockPath: filepath.Join(dataDir, lockFileName),
		IsDev:    isDev,
	}, nil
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
