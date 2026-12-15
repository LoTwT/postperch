package buildinfo

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func repoPaths(t *testing.T) (repoRoot, desktopDir string) {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	desktopDir = filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
	repoRoot = filepath.Clean(filepath.Join(desktopDir, "..", ".."))
	return repoRoot, desktopDir
}

func TestParseSemVerAndShortBundleVersion(t *testing.T) {
	cases := []struct {
		raw        string
		wantShort  string
		wantPrerel string
		wantErr    bool
	}{
		{raw: "0.0.1-dev.0", wantShort: "0.0.1", wantPrerel: "dev.0"},
		{raw: "0.0.1", wantShort: "0.0.1"},
		{raw: "1.2.3-rc.1+build.42", wantShort: "1.2.3", wantPrerel: "rc.1"},
		{raw: "", wantErr: true},
		{raw: "v0.0.1", wantErr: true},
		{raw: "01.0.0", wantErr: true},
		{raw: "0.1", wantErr: true},
	}

	for _, tc := range cases {
		got, err := ParseSemVer(tc.raw)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParseSemVer(%q) succeeded (%+v), want error", tc.raw, got)
			}
			continue
		}
		if err != nil {
			t.Fatalf("ParseSemVer(%q) error: %v", tc.raw, err)
		}
		if got.ShortBundleVersion() != tc.wantShort {
			t.Errorf("ShortBundleVersion(%q) = %q, want %q", tc.raw, got.ShortBundleVersion(), tc.wantShort)
		}
		if got.Prerelease != tc.wantPrerel {
			t.Errorf("Prerelease(%q) = %q, want %q", tc.raw, got.Prerelease, tc.wantPrerel)
		}
	}
}

func TestCurrentAndValidateInjectedVersion(t *testing.T) {
	origVersion, origCommit := ProductVersion, CommitSHA
	t.Cleanup(func() {
		ProductVersion, CommitSHA = origVersion, origCommit
	})

	ProductVersion = ""
	CommitSHA = ""
	info := Current()
	if info.Injected {
		t.Fatalf("expected Injected=false when ProductVersion is empty")
	}
	if info.ProductVersion != DevFallbackVersion {
		t.Fatalf("fallback ProductVersion = %q, want %q", info.ProductVersion, DevFallbackVersion)
	}
	if info.ProductVersion == "0.1.0" {
		t.Fatalf("fallback version must never hardcode 0.1.0")
	}
	if err := ValidateInjectedVersion("0.0.1-dev.0"); err == nil {
		t.Fatalf("expected ValidateInjectedVersion to reject uninjected build")
	}

	ProductVersion = "0.0.1-dev.0"
	CommitSHA = "deadbeef"
	info = Current()
	if !info.Injected || info.ProductVersion != "0.0.1-dev.0" || info.ShortVersion != "0.0.1" || info.CommitSHA != "deadbeef" {
		t.Fatalf("unexpected injected Info: %+v", info)
	}
	if err := ValidateInjectedVersion("0.0.1-dev.0"); err != nil {
		t.Fatalf("ValidateInjectedVersion unexpected error: %v", err)
	}
	if err := ValidateInjectedVersion("0.0.2"); err == nil {
		t.Fatalf("expected ValidateInjectedVersion mismatch error")
	}

	// Stamped ProductVersion used by build-macos.sh strips its prefix cleanly.
	ProductVersion = versionStampPrefix + "0.0.1-dev.0"
	info = Current()
	if !info.Injected || info.ProductVersion != "0.0.1-dev.0" || info.ShortVersion != "0.0.1" {
		t.Fatalf("unexpected stamped Info: %+v", info)
	}
	if err := ValidateInjectedVersion("0.0.1-dev.0"); err != nil {
		t.Fatalf("ValidateInjectedVersion stamped unexpected error: %v", err)
	}

	// Bare stamp prefix without version must be treated as uninjected.
	ProductVersion = versionStampPrefix
	info = Current()
	if info.Injected || info.ProductVersion != DevFallbackVersion {
		t.Fatalf("bare stamp prefix should fall back to %q, got %+v", DevFallbackVersion, info)
	}
}

func TestRootPackageVersionAndBuildScriptConsistency(t *testing.T) {
	repoRoot, desktopDir := repoPaths(t)

	rootVersion, err := ReadRootPackageVersion(repoRoot)
	if err != nil {
		t.Fatalf("ReadRootPackageVersion: %v", err)
	}
	wantShort, err := ShortBundleVersion(rootVersion)
	if err != nil {
		t.Fatalf("ShortBundleVersion(%q): %v", rootVersion, err)
	}

	// Ensure mygo.json follows formal PostPerch identity and never hardcodes a stale version.
	mygoData, err := os.ReadFile(filepath.Join(desktopDir, "mygo.json"))
	if err != nil {
		t.Fatalf("read mygo.json: %v", err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(mygoData, &cfg); err != nil {
		t.Fatalf("parse mygo.json: %v", err)
	}
	if _, hasVersion := cfg["version"]; hasVersion {
		t.Fatalf("apps/desktop/mygo.json must not hardcode version (version derives from root package.json)")
	}
	if cfg["name"] != ProductionAppName {
		t.Fatalf("mygo.json name = %v, want %q", cfg["name"], ProductionAppName)
	}
	if cfg["identifier"] != ProductionBundleID {
		t.Fatalf("mygo.json identifier = %v, want %q", cfg["identifier"], ProductionBundleID)
	}

	// Verify build-macos.sh --print-version parses under macOS /bin/bash and matches root package.json.
	scriptPath := filepath.Join(desktopDir, "scripts", "build-macos.sh")
	cmd := exec.Command("/bin/bash", scriptPath, "--print-version")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("build-macos.sh --print-version failed: %v\n%s", err, out)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	kv := make(map[string]string, len(lines))
	for _, line := range lines {
		k, v, ok := strings.Cut(line, "=")
		if ok {
			kv[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	if kv["PRODUCT_VERSION"] != rootVersion {
		t.Fatalf("build-macos.sh PRODUCT_VERSION = %q, want root package.json %q", kv["PRODUCT_VERSION"], rootVersion)
	}
	if kv["SHORT_VERSION"] != wantShort {
		t.Fatalf("build-macos.sh SHORT_VERSION = %q, want %q", kv["SHORT_VERSION"], wantShort)
	}
}

func TestBuildScriptRejectsUninjectedVersionAndAcceptsInjectedBinary(t *testing.T) {
	repoRoot, desktopDir := repoPaths(t)
	rootVersion, err := ReadRootPackageVersion(repoRoot)
	if err != nil {
		t.Fatalf("ReadRootPackageVersion: %v", err)
	}

	scriptPath := filepath.Join(desktopDir, "scripts", "build-macos.sh")
	tmpDir := t.TempDir()

	// 1. Negative test: a binary compiled without -ldflags ProductVersion injection prints 0.0.0-dev
	//    and MUST be rejected by build-macos.sh --verify-binary.
	uninjectedBin := filepath.Join(tmpDir, "postperch-uninjected")
	buildUninjected := exec.Command("go", "build", "-o", uninjectedBin, "./cmd/postperch")
	buildUninjected.Dir = desktopDir
	buildUninjected.Env = append(os.Environ(), "CGO_ENABLED=0", "GOTOOLCHAIN=auto")
	if out, err := buildUninjected.CombinedOutput(); err != nil {
		t.Fatalf("build uninjected binary: %v\n%s", err, out)
	}

	verifyFail := exec.Command("/bin/bash", scriptPath, "--verify-binary", uninjectedBin)
	out, err := verifyFail.CombinedOutput()
	if err == nil {
		t.Fatalf("expected --verify-binary to reject uninjected binary, but it succeeded:\n%s", out)
	}
	if !strings.Contains(string(out), DevFallbackVersion) {
		t.Fatalf("expected rejection output to mention %q, got:\n%s", DevFallbackVersion, out)
	}

	// 2. Positive test: a binary compiled with exact root version injection passes verification.
	injectedBin := filepath.Join(tmpDir, "postperch-injected")
	ldflags := "-X github.com/LoTwT/postperch/apps/desktop/internal/buildinfo.ProductVersion=" + rootVersion +
		" -X github.com/LoTwT/postperch/apps/desktop/internal/buildinfo.CommitSHA=testcommit"
	buildInjected := exec.Command("go", "build", "-ldflags", ldflags, "-o", injectedBin, "./cmd/postperch")
	buildInjected.Dir = desktopDir
	buildInjected.Env = append(os.Environ(), "CGO_ENABLED=0", "GOTOOLCHAIN=auto")
	if out, err := buildInjected.CombinedOutput(); err != nil {
		t.Fatalf("build injected binary: %v\n%s", err, out)
	}

	verifyOK := exec.Command("/bin/bash", scriptPath, "--verify-binary", injectedBin)
	if out, err := verifyOK.CombinedOutput(); err != nil {
		t.Fatalf("expected --verify-binary to accept injected binary: %v\n%s", err, out)
	}

	// 3. Cross-architecture negative & positive tests: simulate a misspelled ProductVersion
	//    symbol even while mygo.packageVersion carries the exact version string.
	crossArch := "amd64"
	if runtime.GOARCH == "amd64" {
		crossArch = "arm64"
	}
	crossPlatform := "darwin/" + crossArch
	stampedVal := versionStampPrefix + rootVersion

	crossMisspelledBin := filepath.Join(tmpDir, "postperch-cross-misspelled")
	badCrossLDFlags := "-s -w -X github.com/LoTwT/postperch/apps/desktop/internal/buildinfo.ProductVersoin=" + stampedVal +
		" -X github.com/egoist/mygo.packageVersion=" + rootVersion
	buildCrossBad := exec.Command("go", "build", "-trimpath", "-ldflags", badCrossLDFlags, "-o", crossMisspelledBin, "./cmd/postperch")
	buildCrossBad.Dir = desktopDir
	buildCrossBad.Env = append(os.Environ(), "CGO_ENABLED=0", "GOTOOLCHAIN=auto", "GOOS=darwin", "GOARCH="+crossArch)
	if out, err := buildCrossBad.CombinedOutput(); err != nil {
		t.Fatalf("build misspelled cross-arch binary: %v\n%s", err, out)
	}

	verifyCrossBad := exec.Command("/bin/bash", scriptPath, "--platform", crossPlatform, "--verify-binary", crossMisspelledBin)
	if out, err := verifyCrossBad.CombinedOutput(); err == nil {
		t.Fatalf("expected --verify-binary to reject cross-arch binary with misspelled ProductVersion symbol:\n%s", out)
	}

	crossGoodBin := filepath.Join(tmpDir, "postperch-cross-good")
	goodCrossLDFlags := "-s -w -X github.com/LoTwT/postperch/apps/desktop/internal/buildinfo.ProductVersion=" + stampedVal +
		" -X github.com/egoist/mygo.packageVersion=" + rootVersion
	buildCrossGood := exec.Command("go", "build", "-trimpath", "-ldflags", goodCrossLDFlags, "-o", crossGoodBin, "./cmd/postperch")
	buildCrossGood.Dir = desktopDir
	buildCrossGood.Env = append(os.Environ(), "CGO_ENABLED=0", "GOTOOLCHAIN=auto", "GOOS=darwin", "GOARCH="+crossArch)
	if out, err := buildCrossGood.CombinedOutput(); err != nil {
		t.Fatalf("build valid cross-arch binary: %v\n%s", err, out)
	}

	verifyCrossGood := exec.Command("/bin/bash", scriptPath, "--platform", crossPlatform, "--verify-binary", crossGoodBin)
	if out, err := verifyCrossGood.CombinedOutput(); err != nil {
		t.Fatalf("expected --verify-binary to accept valid cross-arch binary: %v\n%s", err, out)
	}
}

func TestThirdPartyNoticesCoversAllLinkedModules(t *testing.T) {
	_, desktopDir := repoPaths(t)

	noticesPath := filepath.Join(desktopDir, "THIRD_PARTY_NOTICES")
	raw, err := os.ReadFile(noticesPath)
	if err != nil {
		t.Fatalf("read THIRD_PARTY_NOTICES: %v", err)
	}
	notices := string(raw)

	// Query every non-stdlib module actually compiled into ./cmd/postperch with CGO_ENABLED=0.
	cmd := exec.Command("go", "list", "-deps", "-f", `{{if and (not .Standard) .Module (not .Module.Main)}}{{.Module.Path}} {{.Module.Version}}{{end}}`, "./cmd/postperch")
	cmd.Dir = desktopDir
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOTOOLCHAIN=auto")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go list -deps ./cmd/postperch: %v\n%s", err, out)
	}

	seen := make(map[string]struct{})
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		entry := strings.TrimSpace(line)
		if entry == "" {
			continue
		}
		if _, ok := seen[entry]; ok {
			continue
		}
		seen[entry] = struct{}{}
		if !strings.Contains(notices, entry) {
			t.Errorf("THIRD_PARTY_NOTICES missing linked module entry %q", entry)
		}
	}
	if len(seen) == 0 {
		t.Fatalf("expected non-empty linked module list")
	}

	// Verify key upstream embedded data/code notices required by desktop.md §7.2 are present.
	for _, required := range []string{
		"go1.27.3",
		"Unicode CLDR 48.0",
		"Unicode Character Database & IDNA 17.0.0",
		"ICU 78.3",
		"V8 branch-heads/13.6",
		"IANA Time Zone Database 2026c",
		"SQLite 3.54.1",
		"musl libc",
		"NixOS/nixpkgs",
		"go-netdb",
	} {
		if !strings.Contains(notices, required) {
			t.Errorf("THIRD_PARTY_NOTICES missing required upstream notice %q", required)
		}
	}
}
