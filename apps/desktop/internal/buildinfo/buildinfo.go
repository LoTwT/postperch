package buildinfo

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"strings"
)

const (
	// DevFallbackVersion is used only when ProductVersion is not injected via -ldflags
	// (for example, bare `go test` or `go run`). Production builds must inject the exact
	// version from the repository root package.json.
	DevFallbackVersion = "0.0.0-dev"

	// versionStampPrefix is optionally prepended by build-macos.sh when injecting ProductVersion
	// via -ldflags so stripped cross-architecture binaries can independently prove that
	// buildinfo.ProductVersion itself (and not another version variable) was linked.
	versionStampPrefix = "postperch.version="

	ProductionAppName  = "PostPerch"
	DevAppName         = "PostPerch Dev"
	ProductionBundleID = "me.eruoo.postperch"
	DevBundleID        = "me.eruoo.postperch.dev"
)

// Build-time metadata injected via -ldflags "-X github.com/LoTwT/postperch/apps/desktop/internal/buildinfo.<Var>=...".
var (
	ProductVersion = ""
	CommitSHA      = ""
	BuildTime      = ""
)

// semverRe follows SemVer 2.0.0 strictly.
var semverRe = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?(?:\+([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?$`)

// SemVer holds parsed SemVer 2.0.0 components.
type SemVer struct {
	Raw        string
	Major      string
	Minor      string
	Patch      string
	Prerelease string
	Build      string
}

// ShortBundleVersion returns the numeric MAJOR.MINOR.PATCH version required by macOS
// CFBundleShortVersionString / CFBundleVersion.
func (v SemVer) ShortBundleVersion() string {
	return v.Major + "." + v.Minor + "." + v.Patch
}

// Info describes resolved build and product version metadata.
type Info struct {
	ProductVersion string
	ShortVersion   string
	CommitSHA      string
	BuildTime      string
	Injected       bool
	IsDevBuild     bool
}

// IsDevBuild reports whether the binary was compiled with `-tags postperch_dev`.
func IsDevBuild() bool {
	return isDevBuild
}

// Current resolves the active product version and VCS commit metadata.
func Current() Info {
	version, injected := resolveInjectedProductVersion()
	if !injected {
		version = DevFallbackVersion
	}

	shortVersion := "0.0.0"
	if parsed, err := ParseSemVer(version); err == nil {
		shortVersion = parsed.ShortBundleVersion()
	}

	commit := strings.TrimSpace(CommitSHA)
	if commit == "" {
		commit = readVCSRevision()
	}
	if commit == "" {
		commit = "unknown"
	}

	return Info{
		ProductVersion: version,
		ShortVersion:   shortVersion,
		CommitSHA:      commit,
		BuildTime:      strings.TrimSpace(BuildTime),
		Injected:       injected,
		IsDevBuild:     isDevBuild,
	}
}

// ParseSemVer parses and validates a SemVer 2.0.0 version string.
func ParseSemVer(raw string) (SemVer, error) {
	trimmed := strings.TrimSpace(raw)
	matches := semverRe.FindStringSubmatch(trimmed)
	if matches == nil {
		return SemVer{}, fmt.Errorf("buildinfo: invalid SemVer 2.0.0 version %q", raw)
	}
	return SemVer{
		Raw:        trimmed,
		Major:      matches[1],
		Minor:      matches[2],
		Patch:      matches[3],
		Prerelease: matches[4],
		Build:      matches[5],
	}, nil
}

// ShortBundleVersion derives the numeric MAJOR.MINOR.PATCH bundle version from a SemVer 2.0.0 string.
func ShortBundleVersion(raw string) (string, error) {
	parsed, err := ParseSemVer(raw)
	if err != nil {
		return "", err
	}
	return parsed.ShortBundleVersion(), nil
}

// ReadRootPackageVersion reads and validates the authoritative product version from the
// repository root package.json.
func ReadRootPackageVersion(repoRoot string) (string, error) {
	pkgPath := filepath.Join(repoRoot, "package.json")
	data, err := os.ReadFile(pkgPath)
	if err != nil {
		return "", fmt.Errorf("buildinfo: read root package.json: %w", err)
	}
	var pkg struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(data, &pkg); err != nil {
		return "", fmt.Errorf("buildinfo: parse root package.json: %w", err)
	}
	parsed, err := ParseSemVer(pkg.Version)
	if err != nil {
		return "", fmt.Errorf("buildinfo: root package.json version invalid: %w", err)
	}
	return parsed.Raw, nil
}

// ValidateInjectedVersion verifies that ProductVersion was explicitly injected via -ldflags
// and matches the expected authoritative version.
func ValidateInjectedVersion(expected string) error {
	expectedSemVer, err := ParseSemVer(expected)
	if err != nil {
		return err
	}
	actual, injected := resolveInjectedProductVersion()
	if !injected {
		return fmt.Errorf("buildinfo: ProductVersion was not injected via -ldflags (expected %q)", expectedSemVer.Raw)
	}
	if actual != expectedSemVer.Raw {
		return fmt.Errorf("buildinfo: injected ProductVersion %q does not match expected %q", actual, expectedSemVer.Raw)
	}
	return nil
}

func resolveInjectedProductVersion() (string, bool) {
	raw := strings.TrimSpace(ProductVersion)
	raw = strings.TrimPrefix(raw, versionStampPrefix)
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false
	}
	return raw, true
}

func readVCSRevision() string {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	for _, setting := range bi.Settings {
		if setting.Key == "vcs.revision" && strings.TrimSpace(setting.Value) != "" {
			return strings.TrimSpace(setting.Value)
		}
	}
	return ""
}
