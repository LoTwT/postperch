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
// this CatalogStore's canonical root and enforces R1-a path-alias protection (including on
// case-insensitive volumes such as macOS APFS without ever blindly lowercasing paths):
//   - Uses os.Stat + os.SameFile along the target's ancestor chain to determine whether the
//     file (or its symlink resolution) belongs to the managed catalog directory.
//   - If it belongs to the managed catalog directory, every segment relative to catalogDir
//     (and the catalogDir root segment itself) MUST match the exact on-disk directory entry
//     name byte-for-byte with zero symlinks below catalogDir (allowing macOS /var <-> /private/var
//     system ancestor firmlinks). Any external symlink alias or case-variant alias (e.g.
//     "Catalog" or "PostPerch.round") is strictly rejected with ErrCatalogPathUnsafe.
//   - Valid managed catalog paths are pinned in memory under their exact on-disk
//     <plugin_id>/<sha256> key matching GCWithProvider.
//   - Regular non-catalog local plugin files outside catalogDir are passed through unchanged.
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

	rootInfo, rootStatErr := os.Stat(realRoot)
	rootExists := rootStatErr == nil && rootInfo.IsDir()

	realPath, evalErr := filepath.EvalSymlinks(absPath)
	if evalErr != nil {
		if errors.Is(evalErr, os.ErrNotExist) {
			// File does not exist yet (or was removed). Check if an existing ancestor already
			// aliases catalogDir via a case variant or symlink, otherwise pin exact lexical match.
			if rootExists {
				if matchedRoot, tail, found := findSameFileAncestor(lexAbs, rootInfo); found {
					if err := verifyExactCatalogPath(realRoot, lexRoot, matchedRoot, tail, false); err != nil {
						return "", func() {}, err
					}
					if len(tail) == 3 {
						return filepath.Join(realRoot, tail[0], tail[1], tail[2]), s.pinVersionKey(tail[0] + "/" + tail[1]), nil
					}
				}
			}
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

	// Primary membership check via real filesystem identity (os.Stat + os.SameFile),
	// immune to case-insensitive volume aliases ("Catalog", "PostPerch.round") and symlinks.
	inCatalogBySameFile := false
	if rootExists {
		if _, _, found := findSameFileAncestor(realPath, rootInfo); found {
			inCatalogBySameFile = true
		}
	}
	inCatalogByLex := isPathWithinRoot(realRoot, realPath) || isPathWithinRoot(lexRoot, realPath)

	if !inCatalogBySameFile && !inCatalogByLex {
		// Non-catalog regular local plugin file (or symlink to a non-catalog local file): pass through.
		return absPath, func() {}, nil
	}

	// Target resolves inside managed catalogDir -> input path MUST ALSO reside directly inside
	// catalogDir (reject external symlink aliases, including those targeting case-variant paths).
	if !rootExists {
		return "", func() {}, fmt.Errorf("%w: catalog directory %q does not exist for %q", ErrCatalogPathUnsafe, realRoot, artifactPath)
	}
	lexMatchedRoot, lexTail, lexFound := findSameFileAncestor(lexAbs, rootInfo)
	if !lexFound {
		return "", func() {}, fmt.Errorf("%w: external symlink alias %q into managed catalog directory is forbidden", ErrCatalogPathUnsafe, artifactPath)
	}

	// Verify exact case-sensitive match against catalogDir root and every on-disk directory entry
	// below catalogDir, with zero symlinks below catalogDir.
	if err := verifyExactCatalogPath(realRoot, lexRoot, lexMatchedRoot, lexTail, true); err != nil {
		return "", func() {}, err
	}

	// Ensure lexAbs and realPath refer to the exact same regular file.
	lexInfo, err := os.Lstat(lexAbs)
	if err != nil {
		return "", func() {}, fmt.Errorf("%w: lstat %q: %v", ErrCatalogPathUnsafe, lexAbs, err)
	}
	realInfo, err := os.Lstat(realPath)
	if err != nil {
		return "", func() {}, fmt.Errorf("%w: lstat %q: %v", ErrCatalogPathUnsafe, realPath, err)
	}
	if !os.SameFile(lexInfo, realInfo) {
		return "", func() {}, fmt.Errorf("%w: artifact path %q does not match resolved target %q", ErrCatalogPathUnsafe, artifactPath, realPath)
	}

	canonicalPath := filepath.Join(realRoot, lexTail[0], lexTail[1], lexTail[2])
	canonicalKey := lexTail[0] + "/" + lexTail[1]
	return canonicalPath, s.pinVersionKey(canonicalKey), nil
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
		// Use both lexical match and real filesystem identity (os.Stat + os.SameFile + on-disk entry names)
		// so GC always matches exact on-disk <plugin_id>/<sha256> directory names without blind lowercasing.
		if key, ok := catalogVersionKeyForPath(canonicalRoot, inst.ArtifactPath); ok {
			ref[key] = struct{}{}
		}
		if ap := strings.TrimSpace(inst.ArtifactPath); ap != "" {
			if realAP, err := filepath.EvalSymlinks(ap); err == nil {
				if key, ok := catalogVersionKeyForPath(canonicalRoot, realAP); ok {
					ref[key] = struct{}{}
				}
				if key, ok := catalogVersionKeyBySameFile(canonicalRoot, realAP); ok {
					ref[key] = struct{}{}
				}
			}
		}
	}
	return ref
}

// findSameFileAncestor walks candidate's ancestor chain using os.Stat + os.SameFile to find
// whether any strict ancestor (or candidate itself) refers to the same directory as rootInfo.
// Returned tail contains the path segments below that matched ancestor in top-down order.
func findSameFileAncestor(candidate string, rootInfo os.FileInfo) (matchedRoot string, tail []string, found bool) {
	if candidate == "" || rootInfo == nil {
		return "", nil, false
	}
	cur := filepath.Clean(candidate)
	var revTail []string
	for {
		if info, err := os.Stat(cur); err == nil && os.SameFile(info, rootInfo) {
			out := make([]string, len(revTail))
			for i := range revTail {
				out[i] = revTail[len(revTail)-1-i]
			}
			return cur, out, true
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", nil, false
		}
		revTail = append(revTail, filepath.Base(cur))
		cur = parent
	}
}

// verifyExactCatalogPath verifies that:
//  1. matchedRoot matches realRoot/lexRoot with exact case-sensitive spelling (including catalogDir's
//     own directory name, rejecting e.g. "Catalog" vs "catalog" on case-insensitive volumes while
//     preserving macOS /var <-> /private/var system root firmlink compatibility);
//  2. tail has exact canonical depth <plugin_id>/<full_sha256>/<entry_filename> with valid components;
//  3. when checkOnDisk is true, no segment below realRoot is a symlink and EVERY segment matches
//     its actual on-disk directory entry name byte-for-byte via os.ReadDir.
func verifyExactCatalogPath(realRoot, lexRoot, matchedRoot string, tail []string, checkOnDisk bool) error {
	canonMatched := canonicalizeDarwinSystemPath(filepath.Clean(matchedRoot))
	if canonMatched != realRoot && canonMatched != lexRoot {
		return fmt.Errorf("%w: catalog root alias %q does not match canonical %q", ErrCatalogPathUnsafe, matchedRoot, realRoot)
	}
	if filepath.Base(canonMatched) != filepath.Base(realRoot) {
		return fmt.Errorf("%w: catalog directory name %q does not match canonical %q", ErrCatalogPathUnsafe, filepath.Base(canonMatched), filepath.Base(realRoot))
	}
	if checkOnDisk {
		if err := verifyExactDiskDirEntry(filepath.Dir(realRoot), filepath.Base(canonMatched)); err != nil {
			return err
		}
	}

	if len(tail) != 3 {
		return fmt.Errorf("%w: catalog artifact path must have exact <plugin_id>/<full_sha256>/<entry_filename> layout", ErrCatalogPathUnsafe)
	}
	if err := validateCatalogPathComponents(tail[0], tail[1], tail[2]); err != nil {
		return err
	}
	if !checkOnDisk {
		return nil
	}

	curDir := realRoot
	for i, seg := range tail {
		if err := verifyExactDiskDirEntry(curDir, seg); err != nil {
			return err
		}
		nextPath := filepath.Join(curDir, seg)
		info, err := os.Lstat(nextPath)
		if err != nil {
			return fmt.Errorf("%w: lstat %q: %v", ErrCatalogPathUnsafe, nextPath, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: symlink %q inside managed catalog path is forbidden", ErrCatalogPathUnsafe, nextPath)
		}
		if i < 2 {
			if !info.IsDir() {
				return fmt.Errorf("%w: %q is not a directory", ErrCatalogPathUnsafe, nextPath)
			}
		} else {
			if !info.Mode().IsRegular() {
				return fmt.Errorf("%w: %q is not a regular file", ErrCatalogPathUnsafe, nextPath)
			}
		}
		curDir = nextPath
	}
	return nil
}

// verifyExactDiskDirEntry checks via os.ReadDir that parentDir contains a direct entry whose
// on-disk filename equals exactName byte-for-byte (case-sensitively even on case-insensitive volumes).
func verifyExactDiskDirEntry(parentDir, exactName string) error {
	entries, err := os.ReadDir(parentDir)
	if err != nil {
		return fmt.Errorf("%w: read dir %q: %v", ErrCatalogPathUnsafe, parentDir, err)
	}
	for _, entry := range entries {
		if entry.Name() == exactName {
			return nil
		}
	}
	return fmt.Errorf("%w: path segment %q does not match exact on-disk entry in %q", ErrCatalogPathUnsafe, exactName, parentDir)
}

func catalogVersionKeyBySameFile(canonicalRoot, candidate string) (string, bool) {
	rootInfo, err := os.Stat(canonicalRoot)
	if err != nil || !rootInfo.IsDir() {
		return "", false
	}
	_, tail, found := findSameFileAncestor(candidate, rootInfo)
	if !found || len(tail) < 2 {
		return "", false
	}
	diskPlugin, ok := resolveExactDiskEntryName(canonicalRoot, tail[0])
	if !ok || official.ValidatePluginID(diskPlugin) != nil {
		return "", false
	}
	diskSHA, ok := resolveExactDiskEntryName(filepath.Join(canonicalRoot, diskPlugin), tail[1])
	if !ok || official.ValidateSHA256Hex(diskSHA) != nil {
		return "", false
	}
	return diskPlugin + "/" + diskSHA, true
}

func resolveExactDiskEntryName(parentDir, segment string) (string, bool) {
	targetInfo, err := os.Lstat(filepath.Join(parentDir, segment))
	if err != nil {
		return "", false
	}
	entries, err := os.ReadDir(parentDir)
	if err != nil {
		return "", false
	}
	for _, entry := range entries {
		if entry.Name() == segment {
			return entry.Name(), true
		}
	}
	for _, entry := range entries {
		info, statErr := os.Lstat(filepath.Join(parentDir, entry.Name()))
		if statErr == nil && os.SameFile(info, targetInfo) {
			return entry.Name(), true
		}
	}
	return "", false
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
	sha := parts[1]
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
