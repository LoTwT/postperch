package scheduler

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	"github.com/LoTwT/postperch/apps/desktop/internal/plugins"
	"github.com/LoTwT/postperch/apps/desktop/plugins/official"
)

var (
	// ErrCatalogStoreUnavailable indicates no catalog root directory was configured.
	ErrCatalogStoreUnavailable = errors.New("scheduler: official catalog store directory not configured")
	// ErrCatalogPathUnsafe indicates path traversal, invalid identifier, or forbidden symlink.
	ErrCatalogPathUnsafe = errors.New("scheduler: unsafe official catalog path")
	// ErrCatalogArtifactCorrupted indicates an already-published content-addressed artifact failed SHA-256 verification.
	ErrCatalogArtifactCorrupted = errors.New("scheduler: published catalog artifact SHA-256 mismatch")
)

// CatalogGCResult summarizes what reference-counted catalog garbage collection removed or kept.
type CatalogGCResult struct {
	RemovedDirs []string
	KeptDirs    []string
}

// CatalogStore manages immutable content-addressed official plugin artifacts at:
//
//	<catalog_root>/<plugin_id>/<full_sha256>/<entry_filename>
//
// Directories are created with 0700 and artifact files with 0600. Existing published artifacts
// are never overwritten in place; unreferenced obsolete versions are reclaimed by GC.
// Active in-flight installs/reauthorizations hold in-memory version pins so GC never deletes
// a catalog artifact between read/validation and DB reference commit.
type CatalogStore struct {
	rootDir string
	mu      sync.Mutex
	pins    map[string]int
}

// NewCatalogStore constructs a CatalogStore rooted at rootDir (typically <data_dir>/plugins/catalog).
func NewCatalogStore(rootDir string) *CatalogStore {
	return &CatalogStore{
		rootDir: strings.TrimSpace(rootDir),
		pins:    make(map[string]int),
	}
}

// ValidateAndPinArtifactPath resolves the real filesystem identity of artifactPath relative to
// this CatalogStore's canonical root and enforces R1-a path-alias protection:
//   - If artifactPath resolves (via EvalSymlinks) into the managed catalog directory, it MUST
//     also lexically reside inside the managed catalog directory with zero symlinks below the
//     catalog root (allowing macOS /var <-> /private/var system root firmlinks). External symlink
//     aliases pointing into the managed catalog directory are strictly rejected with ErrCatalogPathUnsafe.
//   - Valid managed catalog paths are pinned in memory under their canonical <plugin_id>/<sha256>
//     key and the canonical path is returned so pin, read, DB persistence, and GC share one identity.
//   - Regular non-catalog local plugin files outside the catalog directory are passed through unchanged.
func (s *CatalogStore) ValidateAndPinArtifactPath(artifactPath string) (string, func(), error) {
	trimmed := strings.TrimSpace(artifactPath)
	if trimmed == "" {
		return "", func() {}, domain.InvalidArgument("artifact_path must be a non-empty string")
	}
	absPath, err := filepath.Abs(trimmed)
	if err != nil {
		return "", func() {}, fmt.Errorf("resolve artifact_path: %w", err)
	}
	if s == nil || strings.TrimSpace(s.rootDir) == "" {
		return absPath, func() {}, nil
	}

	realRoot, err := canonicalizeExistingOrAncestor(s.rootDir)
	if err != nil {
		return "", func() {}, err
	}
	lexRoot := canonicalizeDarwinSystemPath(filepath.Clean(s.rootDir))
	lexAbs := canonicalizeDarwinSystemPath(filepath.Clean(absPath))

	realPath, evalErr := filepath.EvalSymlinks(absPath)
	if evalErr != nil {
		if errors.Is(evalErr, os.ErrNotExist) {
			// File may not exist yet or was removed; if lexical path targets catalog, still check
			// no symlink alias exists along existing ancestors, otherwise let caller report ENOENT.
			if key, ok := catalogVersionKeyForPath(realRoot, lexAbs); ok {
				return absPath, s.pinVersionKey(key), nil
			}
			if key, ok := catalogVersionKeyForPath(lexRoot, lexAbs); ok {
				return absPath, s.pinVersionKey(key), nil
			}
			return absPath, func() {}, nil
		}
		return "", func() {}, fmt.Errorf("resolve artifact symlinks %q: %w", absPath, evalErr)
	}
	realPath = canonicalizeDarwinSystemPath(filepath.Clean(realPath))

	realKey, realInCatalog := catalogVersionKeyForPath(realRoot, realPath)
	if !realInCatalog {
		// Also check whether realPath points anywhere inside realRoot (even a non-version path).
		if isPathWithinRoot(realRoot, realPath) {
			return "", func() {}, fmt.Errorf("%w: artifact %q resolves into managed catalog directory at non-canonical location", ErrCatalogPathUnsafe, artifactPath)
		}
		// Non-catalog regular local plugin file: pass through without interference.
		return absPath, func() {}, nil
	}

	// Real target resides inside managed catalog directory -> verify lexical path is also inside
	// catalog directory (reject external symlink aliases pointing into catalogDir).
	lexKeyReal, okReal := catalogVersionKeyForPath(realRoot, lexAbs)
	lexKeyRaw, okRaw := catalogVersionKeyForPath(lexRoot, lexAbs)
	if (!okReal || lexKeyReal != realKey) && (!okRaw || lexKeyRaw != realKey) {
		return "", func() {}, fmt.Errorf("%w: external symlink alias %q into managed catalog directory is forbidden", ErrCatalogPathUnsafe, artifactPath)
	}

	// Ensure no symlink exists below realRoot down to the artifact file itself.
	if err := verifyNoSymlinkBelowRoot(realRoot, realPath); err != nil {
		return "", func() {}, err
	}
	if okReal {
		if err := verifyNoSymlinkBelowRoot(realRoot, lexAbs); err != nil {
			return "", func() {}, err
		}
	} else {
		if err := verifyNoSymlinkBelowRoot(lexRoot, lexAbs); err != nil {
			return "", func() {}, err
		}
	}

	return realPath, s.pinVersionKey(realKey), nil
}

// PinArtifactPath increments an in-memory reference pin for the catalog version directory
// containing artifactPath (if it resides under this store's rootDir) and returns an idempotent
// unpin function. While pinned, GC will never delete that <plugin_id>/<full_sha256> directory.
func (s *CatalogStore) PinArtifactPath(artifactPath string) func() {
	_, unpin, err := s.ValidateAndPinArtifactPath(artifactPath)
	if err != nil {
		return func() {}
	}
	return unpin
}

func (s *CatalogStore) pinVersionKey(key string) func() {
	if s == nil || key == "" {
		return func() {}
	}
	s.mu.Lock()
	if s.pins == nil {
		s.pins = make(map[string]int)
	}
	s.pins[key]++
	s.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			if cur := s.pins[key]; cur <= 1 {
				delete(s.pins, key)
			} else {
				s.pins[key] = cur - 1
			}
			s.mu.Unlock()
		})
	}
}

// RootDir returns the configured catalog root directory.
func (s *CatalogStore) RootDir() string {
	if s == nil {
		return ""
	}
	return s.rootDir
}

// ArtifactPath computes the validated content-addressed path for a catalog item without touching disk.
func (s *CatalogStore) ArtifactPath(pluginID, fullSHA256, entryFilename string) (string, error) {
	if s == nil || strings.TrimSpace(s.rootDir) == "" {
		return "", ErrCatalogStoreUnavailable
	}
	if err := validateCatalogPathComponents(pluginID, fullSHA256, entryFilename); err != nil {
		return "", err
	}
	canonicalRoot, err := validateRootPathNoSymlink(s.rootDir, false)
	if err != nil {
		return "", err
	}
	target := filepath.Join(canonicalRoot, pluginID, fullSHA256, entryFilename)
	if err := ensureStrictlyWithinRoot(canonicalRoot, target); err != nil {
		return "", err
	}
	return target, nil
}

// Materialize atomically writes item.SourceBytes to:
//
//	<catalog_root>/<plugin_id>/<full_sha256>/<entry_filename>
//
// If the target already exists with an exact matching SHA-256, it is reused without overwriting.
// If the target exists with mismatched bytes or as a symlink/non-regular file, Materialize fails closed.
func (s *CatalogStore) Materialize(item official.CatalogItem) (string, error) {
	if s == nil || strings.TrimSpace(s.rootDir) == "" {
		return "", ErrCatalogStoreUnavailable
	}
	if err := validateCatalogPathComponents(item.ID, item.ArtifactSHA256, item.EntryFilename); err != nil {
		return "", err
	}
	if len(item.SourceBytes) == 0 {
		return "", fmt.Errorf("%w: source bytes empty for %q", official.ErrCatalogItemInvalid, item.ID)
	}
	computedSHA := plugins.ComputeArtifactHash(item.SourceBytes)
	if computedSHA != item.ArtifactSHA256 {
		return "", fmt.Errorf("%w: source bytes SHA-256 %s does not match declared %s", official.ErrCatalogItemInvalid, computedSHA, item.ArtifactSHA256)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	canonicalRoot, err := validateRootPathNoSymlink(s.rootDir, true)
	if err != nil {
		return "", err
	}
	pluginDir, err := ensureSubdirNoSymlink(canonicalRoot, item.ID)
	if err != nil {
		return "", err
	}
	versionDir, err := ensureSubdirNoSymlink(pluginDir, item.ArtifactSHA256)
	if err != nil {
		return "", err
	}

	targetPath := filepath.Join(versionDir, item.EntryFilename)
	if err := ensureStrictlyWithinRoot(canonicalRoot, targetPath); err != nil {
		return "", err
	}

	// Check existing target first: reuse on exact SHA-256 match, NEVER overwrite published files.
	if info, statErr := os.Lstat(targetPath); statErr == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("%w: target artifact %q is a symlink", ErrCatalogPathUnsafe, targetPath)
		}
		if !info.Mode().IsRegular() {
			return "", fmt.Errorf("%w: target artifact %q is not a regular file", ErrCatalogPathUnsafe, targetPath)
		}
		existingBytes, readErr := os.ReadFile(targetPath)
		if readErr != nil {
			return "", fmt.Errorf("read existing catalog artifact %q: %w", targetPath, readErr)
		}
		existingSHA := plugins.ComputeArtifactHash(existingBytes)
		if existingSHA != item.ArtifactSHA256 {
			return "", fmt.Errorf("%w: %q has sha256 %s, expected %s", ErrCatalogArtifactCorrupted, targetPath, existingSHA, item.ArtifactSHA256)
		}
		if info.Mode().Perm() != 0o600 {
			if chmodErr := os.Chmod(targetPath, 0o600); chmodErr != nil {
				return "", fmt.Errorf("tighten catalog artifact permissions %q: %w", targetPath, chmodErr)
			}
		}
		return targetPath, nil
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return "", fmt.Errorf("lstat catalog artifact %q: %w", targetPath, statErr)
	}

	// Atomic write in the same directory: temp (0600) + write + fsync + close + rename + read-back verify.
	tmpFile, err := os.CreateTemp(versionDir, ".tmp-*")
	if err != nil {
		return "", fmt.Errorf("create temp catalog artifact in %q: %w", versionDir, err)
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmpFile.Chmod(0o600); err != nil {
		_ = tmpFile.Close()
		return "", fmt.Errorf("chmod temp catalog artifact %q: %w", tmpPath, err)
	}
	if _, err := tmpFile.Write(item.SourceBytes); err != nil {
		_ = tmpFile.Close()
		return "", fmt.Errorf("write temp catalog artifact %q: %w", tmpPath, err)
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return "", fmt.Errorf("fsync temp catalog artifact %q: %w", tmpPath, err)
	}
	if err := tmpFile.Close(); err != nil {
		return "", fmt.Errorf("close temp catalog artifact %q: %w", tmpPath, err)
	}

	// Re-verify versionDir and targetPath have no symlink before atomic rename.
	if err := verifyDirNoSymlink(versionDir); err != nil {
		return "", err
	}
	if info, statErr := os.Lstat(targetPath); statErr == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return "", fmt.Errorf("%w: target artifact %q is unsafe", ErrCatalogPathUnsafe, targetPath)
		}
		existingBytes, readErr := os.ReadFile(targetPath)
		if readErr != nil {
			return "", fmt.Errorf("read existing catalog artifact %q: %w", targetPath, readErr)
		}
		if plugins.ComputeArtifactHash(existingBytes) != item.ArtifactSHA256 {
			return "", fmt.Errorf("%w: %q already exists with mismatched SHA-256", ErrCatalogArtifactCorrupted, targetPath)
		}
		return targetPath, nil
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return "", fmt.Errorf("lstat catalog artifact %q: %w", targetPath, statErr)
	}

	if err := os.Rename(tmpPath, targetPath); err != nil {
		return "", fmt.Errorf("rename catalog artifact to %q: %w", targetPath, err)
	}
	cleanupTmp = false
	fsyncDirBestEffort(versionDir)

	// Read-back verification: ensure regular file (not symlink) and exact SHA-256 match.
	finalInfo, err := os.Lstat(targetPath)
	if err != nil {
		return "", fmt.Errorf("verify materialized catalog artifact %q: %w", targetPath, err)
	}
	if finalInfo.Mode()&os.ModeSymlink != 0 || !finalInfo.Mode().IsRegular() {
		return "", fmt.Errorf("%w: materialized artifact %q is not a regular file", ErrCatalogPathUnsafe, targetPath)
	}
	verifyBytes, err := os.ReadFile(targetPath)
	if err != nil {
		return "", fmt.Errorf("read-back catalog artifact %q: %w", targetPath, err)
	}
	if gotSHA := plugins.ComputeArtifactHash(verifyBytes); gotSHA != item.ArtifactSHA256 {
		return "", fmt.Errorf("%w: read-back sha256 %s != expected %s", ErrCatalogArtifactCorrupted, gotSHA, item.ArtifactSHA256)
	}
	return targetPath, nil
}

// GC scans <catalog_root>/<plugin_id>/<full_sha256> and removes a version directory ONLY when:
//  1. NO row in instances references that <full_sha256> version directory (neither via artifact_path
//     nor via (plugin_id, approved_sha256)),
//  2. NO active in-memory pin holds that version directory (in-flight install/reauthorize), AND
//  3. <full_sha256> is NOT the latest SHA-256 currently published in catalog for <plugin_id>.
//
// Symlinks are strictly skipped and never followed.
func (s *CatalogStore) GC(instances []domain.PluginInstance, catalog *official.Catalog) (CatalogGCResult, error) {
	return s.GCWithProvider(func() ([]domain.PluginInstance, error) {
		return instances, nil
	}, catalog)
}

// GCWithProvider atomically acquires the catalog lock BEFORE reading DB references via
// listInstances, merges active in-memory pins, and deletes unreferenced obsolete versions under
// the same lock so concurrent installs/upgrades cannot lose an artifact between validation and DB commit.
func (s *CatalogStore) GCWithProvider(
	listInstances func() ([]domain.PluginInstance, error),
	catalog *official.Catalog,
) (CatalogGCResult, error) {
	var res CatalogGCResult
	if s == nil || strings.TrimSpace(s.rootDir) == "" {
		return res, nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if _, err := os.Lstat(s.rootDir); errors.Is(err, os.ErrNotExist) {
		return res, nil
	}
	canonicalRoot, err := validateRootPathNoSymlink(s.rootDir, false)
	if err != nil {
		return res, err
	}
	if realRoot, evalErr := canonicalizeExistingOrAncestor(canonicalRoot); evalErr == nil {
		canonicalRoot = realRoot
	}
	info, err := os.Lstat(canonicalRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return res, nil
		}
		return res, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return res, fmt.Errorf("%w: catalog root %q is not a real directory", ErrCatalogPathUnsafe, canonicalRoot)
	}

	var instances []domain.PluginInstance
	if listInstances != nil {
		instances, err = listInstances()
		if err != nil {
			return res, err
		}
	}

	referenced := buildReferencedCatalogVersions(canonicalRoot, instances)
	for key, count := range s.pins {
		if count > 0 {
			referenced[key] = struct{}{}
		}
	}

	pluginEntries, err := os.ReadDir(canonicalRoot)
	if err != nil {
		return res, fmt.Errorf("read catalog root %q: %w", canonicalRoot, err)
	}
	for _, pluginEntry := range pluginEntries {
		pluginID := pluginEntry.Name()
		if err := official.ValidatePluginID(pluginID); err != nil {
			continue
		}
		pluginDir := filepath.Join(canonicalRoot, pluginID)
		pInfo, err := os.Lstat(pluginDir)
		if err != nil || pInfo.Mode()&os.ModeSymlink != 0 || !pInfo.IsDir() {
			continue
		}

		latestSHA, hasLatest := "", false
		if catalog != nil {
			latestSHA, hasLatest = catalog.LatestSHA256(pluginID)
		}

		versionEntries, err := os.ReadDir(pluginDir)
		if err != nil {
			continue
		}
		for _, verEntry := range versionEntries {
			shaDirName := verEntry.Name()
			if err := official.ValidateSHA256Hex(shaDirName); err != nil {
				continue
			}
			versionDir := filepath.Join(pluginDir, shaDirName)
			vInfo, err := os.Lstat(versionDir)
			if err != nil || vInfo.Mode()&os.ModeSymlink != 0 || !vInfo.IsDir() {
				continue
			}

			key := pluginID + "/" + shaDirName
			if _, inUse := referenced[key]; inUse {
				res.KeptDirs = append(res.KeptDirs, versionDir)
				continue
			}
			if hasLatest && strings.EqualFold(latestSHA, shaDirName) {
				res.KeptDirs = append(res.KeptDirs, versionDir)
				continue
			}

			if removeErr := safeRemoveVersionDir(canonicalRoot, versionDir); removeErr == nil {
				res.RemovedDirs = append(res.RemovedDirs, versionDir)
			}
		}

		// Clean up empty <plugin_id> directory after reclaiming obsolete versions.
		if remaining, err := os.ReadDir(pluginDir); err == nil && len(remaining) == 0 {
			_ = os.Remove(pluginDir)
		}
	}

	slices.Sort(res.RemovedDirs)
	slices.Sort(res.KeptDirs)
	return res, nil
}

func buildReferencedCatalogVersions(canonicalRoot string, instances []domain.PluginInstance) map[string]struct{} {
	ref := make(map[string]struct{}, len(instances)*2)
	for _, inst := range instances {
		// Protection 1: reference by (plugin_id, approved_sha256).
		if pid := strings.TrimSpace(inst.PluginID); official.ValidatePluginID(pid) == nil {
			sha := strings.ToLower(strings.TrimSpace(inst.ApprovedSHA256))
			if official.ValidateSHA256Hex(sha) == nil {
				ref[pid+"/"+sha] = struct{}{}
			}
		}

		// Protection 2: reference by artifact_path residing under canonicalRoot/<plugin_id>/<sha256>/...
		// Check both canonicalized lexical path and real EvalSymlinks path for macOS /var <-> /private/var consistency.
		if key, ok := catalogVersionKeyForPath(canonicalRoot, inst.ArtifactPath); ok {
			ref[key] = struct{}{}
		}
		if ap := strings.TrimSpace(inst.ArtifactPath); ap != "" {
			if realAP, err := filepath.EvalSymlinks(ap); err == nil {
				if key, ok := catalogVersionKeyForPath(canonicalRoot, realAP); ok {
					ref[key] = struct{}{}
				}
			}
		}
	}
	return ref
}

func isPathWithinRoot(canonicalRoot, candidate string) bool {
	if canonicalRoot == "" || candidate == "" {
		return false
	}
	rel, err := filepath.Rel(canonicalRoot, candidate)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) && !filepath.IsAbs(rel)
}

func canonicalizeExistingOrAncestor(raw string) (string, error) {
	abs, err := filepath.Abs(strings.TrimSpace(raw))
	if err != nil {
		return "", err
	}
	clean := canonicalizeDarwinSystemPath(filepath.Clean(abs))
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return canonicalizeDarwinSystemPath(filepath.Clean(resolved)), nil
	}
	// Walk upward to the deepest existing ancestor, EvalSymlinks it, then re-append missing tail.
	cur := clean
	var tail []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return clean, nil
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			out := canonicalizeDarwinSystemPath(filepath.Clean(resolved))
			for i := len(tail) - 1; i >= 0; i-- {
				out = filepath.Join(out, tail[i])
			}
			return filepath.Clean(out), nil
		}
	}
}

func verifyNoSymlinkBelowRoot(root, target string) error {
	rel, err := filepath.Rel(root, target)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return fmt.Errorf("%w: path %q is outside catalog root %q", ErrCatalogPathUnsafe, target, root)
	}
	cur := root
	for _, part := range strings.Split(rel, string(os.PathSeparator)) {
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		info, statErr := os.Lstat(cur)
		if statErr != nil {
			return fmt.Errorf("%w: lstat %q: %v", ErrCatalogPathUnsafe, cur, statErr)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: symlink %q inside managed catalog path is forbidden", ErrCatalogPathUnsafe, cur)
		}
	}
	return nil
}

func catalogVersionKeyForPath(canonicalRoot, artifactPath string) (string, bool) {
	ap := strings.TrimSpace(artifactPath)
	if ap == "" || canonicalRoot == "" {
		return "", false
	}
	canonAP := canonicalizeDarwinSystemPath(filepath.Clean(ap))
	rel, err := filepath.Rel(canonicalRoot, canonAP)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", false
	}
	parts := strings.Split(rel, string(os.PathSeparator))
	if len(parts) < 2 {
		return "", false
	}
	pluginID := parts[0]
	sha := strings.ToLower(parts[1])
	if official.ValidatePluginID(pluginID) != nil || official.ValidateSHA256Hex(sha) != nil {
		return "", false
	}
	return pluginID + "/" + sha, true
}

func safeRemoveVersionDir(canonicalRoot, versionDir string) error {
	if err := ensureStrictlyWithinRoot(canonicalRoot, versionDir); err != nil {
		return err
	}
	vInfo, err := os.Lstat(versionDir)
	if err != nil {
		return err
	}
	if vInfo.Mode()&os.ModeSymlink != 0 || !vInfo.IsDir() {
		return fmt.Errorf("%w: refusing to remove non-directory %q", ErrCatalogPathUnsafe, versionDir)
	}
	entries, err := os.ReadDir(versionDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		child := filepath.Join(versionDir, entry.Name())
		cInfo, statErr := os.Lstat(child)
		if statErr != nil {
			return statErr
		}
		// Never follow symlinks or recursively delete unexpected subdirectories.
		if cInfo.Mode()&os.ModeSymlink != 0 || cInfo.IsDir() {
			return fmt.Errorf("%w: unexpected entry %q inside catalog version dir", ErrCatalogPathUnsafe, child)
		}
		if err := os.Remove(child); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return os.Remove(versionDir)
}

func validateCatalogPathComponents(pluginID, fullSHA256, entryFilename string) error {
	if err := official.ValidatePluginID(pluginID); err != nil {
		return fmt.Errorf("%w: %v", ErrCatalogPathUnsafe, err)
	}
	if err := official.ValidateSHA256Hex(fullSHA256); err != nil {
		return fmt.Errorf("%w: %v", ErrCatalogPathUnsafe, err)
	}
	if err := official.ValidateEntryFilename(entryFilename); err != nil {
		return fmt.Errorf("%w: %v", ErrCatalogPathUnsafe, err)
	}
	return nil
}

// validateRootPathNoSymlink inspects every path segment of rawRoot with os.Lstat.
// On macOS, SIP-protected system firmlinks /tmp -> private/tmp and /var -> private/var are
// canonicalized when appearing as ancestors; every other symlink is strictly rejected.
// When create is true, missing tail directories are created with mode 0700.
func validateRootPathNoSymlink(rawRoot string, create bool) (string, error) {
	if strings.TrimSpace(rawRoot) == "" {
		return "", ErrCatalogStoreUnavailable
	}
	if strings.ContainsRune(rawRoot, 0) {
		return "", fmt.Errorf("%w: catalog root contains NUL", ErrCatalogPathUnsafe)
	}
	if !filepath.IsAbs(rawRoot) {
		return "", fmt.Errorf("%w: catalog root %q must be absolute", ErrCatalogPathUnsafe, rawRoot)
	}
	clean := filepath.Clean(rawRoot)
	if clean == string(os.PathSeparator) {
		return "", fmt.Errorf("%w: catalog root cannot be filesystem root", ErrCatalogPathUnsafe)
	}

	trimmed := strings.TrimPrefix(clean, string(os.PathSeparator))
	parts := strings.Split(trimmed, string(os.PathSeparator))
	cur := string(os.PathSeparator)

	for i, part := range parts {
		if part == "" {
			continue
		}
		next := filepath.Join(cur, part)
		isTarget := (i == len(parts)-1)

		info, err := os.Lstat(next)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return "", fmt.Errorf("%w: lstat %q: %v", ErrCatalogPathUnsafe, next, err)
			}
			if !create {
				cur = filepath.Join(append([]string{cur}, parts[i:]...)...)
				return filepath.Clean(cur), nil
			}
			if mkErr := os.Mkdir(next, 0o700); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
				return "", fmt.Errorf("create catalog directory %q: %w", next, mkErr)
			}
			info, err = os.Lstat(next)
			if err != nil {
				return "", fmt.Errorf("%w: lstat created %q: %v", ErrCatalogPathUnsafe, next, err)
			}
		}

		if info.Mode()&os.ModeSymlink != 0 {
			canonical, ok := allowDarwinSystemRootSymlink(next)
			if !ok || isTarget {
				return "", fmt.Errorf("%w: symlink %q is forbidden", ErrCatalogPathUnsafe, next)
			}
			next = canonical
			info, err = os.Lstat(next)
			if err != nil {
				return "", fmt.Errorf("%w: lstat %q: %v", ErrCatalogPathUnsafe, next, err)
			}
			if info.Mode()&os.ModeSymlink != 0 {
				return "", fmt.Errorf("%w: symlink %q is forbidden", ErrCatalogPathUnsafe, next)
			}
		}
		if !info.IsDir() {
			return "", fmt.Errorf("%w: %q is not a directory", ErrCatalogPathUnsafe, next)
		}
		cur = next
	}

	if create {
		if err := os.Chmod(cur, 0o700); err != nil {
			return "", fmt.Errorf("chmod catalog root %q: %w", cur, err)
		}
	}
	return filepath.Clean(cur), nil
}

func ensureSubdirNoSymlink(parent, name string) (string, error) {
	if err := verifyDirNoSymlink(parent); err != nil {
		return "", err
	}
	child := filepath.Join(parent, name)
	info, err := os.Lstat(child)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("%w: lstat %q: %v", ErrCatalogPathUnsafe, child, err)
		}
		if mkErr := os.Mkdir(child, 0o700); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
			return "", fmt.Errorf("create catalog subdir %q: %w", child, mkErr)
		}
		info, err = os.Lstat(child)
		if err != nil {
			return "", fmt.Errorf("%w: lstat created %q: %v", ErrCatalogPathUnsafe, child, err)
		}
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("%w: symlink %q is forbidden", ErrCatalogPathUnsafe, child)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%w: %q is not a directory", ErrCatalogPathUnsafe, child)
	}
	if info.Mode().Perm() != 0o700 {
		if err := os.Chmod(child, 0o700); err != nil {
			return "", fmt.Errorf("chmod catalog subdir %q: %w", child, err)
		}
	}
	return child, nil
}

func verifyDirNoSymlink(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("%w: lstat %q: %v", ErrCatalogPathUnsafe, dir, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("%w: %q is not a real directory", ErrCatalogPathUnsafe, dir)
	}
	return nil
}

func ensureStrictlyWithinRoot(canonicalRoot, target string) error {
	rel, err := filepath.Rel(canonicalRoot, target)
	if err != nil {
		return fmt.Errorf("%w: rel(%q, %q): %v", ErrCatalogPathUnsafe, canonicalRoot, target, err)
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		return fmt.Errorf("%w: path %q escapes catalog root %q", ErrCatalogPathUnsafe, target, canonicalRoot)
	}
	return nil
}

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

func canonicalizeDarwinSystemPath(p string) string {
	clean := filepath.Clean(p)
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

func fsyncDirBestEffort(dir string) {
	f, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = f.Sync()
	_ = f.Close()
}

// isRegularNonSymlinkFile is used by tests/helpers when inspecting materialized artifacts.
func isRegularNonSymlinkFile(info fs.FileInfo) bool {
	return info != nil && info.Mode()&os.ModeSymlink == 0 && info.Mode().IsRegular()
}
