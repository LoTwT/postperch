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

func desktopDirPath(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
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
		{raw: "1.2.3-0a", wantShort: "1.2.3", wantPrerel: "0a"},
		{raw: "1.2.3-alpha.0", wantShort: "1.2.3", wantPrerel: "alpha.0"},
		{raw: "1.2.3+01", wantShort: "1.2.3"},
		{raw: "", wantErr: true},
		{raw: "v0.0.1", wantErr: true},
		{raw: "01.0.0", wantErr: true},
		{raw: "0.1", wantErr: true},
		{raw: "1.2.3-01", wantErr: true},
		{raw: "1.2.3-rc.01", wantErr: true},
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

func TestCurrentVersionResolution(t *testing.T) {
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

	ProductVersion = "0.0.1-dev.0"
	CommitSHA = "deadbeef"
	info = Current()
	if !info.Injected || info.ProductVersion != "0.0.1-dev.0" || info.ShortVersion != "0.0.1" || info.CommitSHA != "deadbeef" {
		t.Fatalf("unexpected injected Info: %+v", info)
	}

	// Stamped ProductVersion used by build-macos.sh strips its prefix cleanly.
	ProductVersion = versionStampPrefix + "0.0.1-dev.0"
	info = Current()
	if !info.Injected || info.ProductVersion != "0.0.1-dev.0" || info.ShortVersion != "0.0.1" {
		t.Fatalf("unexpected stamped Info: %+v", info)
	}

	// Bare stamp prefix without version must be treated as uninjected.
	ProductVersion = versionStampPrefix
	info = Current()
	if info.Injected || info.ProductVersion != DevFallbackVersion {
		t.Fatalf("bare stamp prefix should fall back to %q, got %+v", DevFallbackVersion, info)
	}
}

func TestReadDesktopVersionValidation(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		content string
		want    string
		wantErr bool
	}{
		{name: "valid_with_newline", content: "0.0.1-dev.0\n", want: "0.0.1-dev.0"},
		{name: "valid_crlf", content: "1.2.3\r\n", want: "1.2.3"},
		{name: "empty", content: "\n", wantErr: true},
		{name: "multiline", content: "0.0.1-dev.0\n0.0.2\n", wantErr: true},
		{name: "invalid_semver", content: "v0.0.1\n", wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "VERSION"), []byte(tc.content), 0o600); err != nil {
				t.Fatalf("write VERSION: %v", err)
			}
			got, err := ReadDesktopVersion(dir)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ReadDesktopVersion(%q) = %q, want error", tc.content, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ReadDesktopVersion(%q) error: %v", tc.content, err)
			}
			if got != tc.want {
				t.Fatalf("ReadDesktopVersion(%q) = %q, want %q", tc.content, got, tc.want)
			}
		})
	}
}

func TestSemVerPrereleaseParityBetweenGoAndBuildScript(t *testing.T) {
	t.Parallel()

	desktopDir := desktopDirPath(t)
	scriptBytes, err := os.ReadFile(filepath.Join(desktopDir, "scripts", "build-macos.sh"))
	if err != nil {
		t.Fatalf("read build-macos.sh: %v", err)
	}
	noticesBytes, err := os.ReadFile(filepath.Join(desktopDir, "THIRD_PARTY_NOTICES"))
	if err != nil {
		t.Fatalf("read THIRD_PARTY_NOTICES: %v", err)
	}

	cases := []struct {
		version   string
		wantShort string
		wantValid bool
	}{
		{version: "0.0.1-dev.0", wantShort: "0.0.1", wantValid: true},
		{version: "1.2.3-0a", wantShort: "1.2.3", wantValid: true},
		{version: "1.2.3-alpha.0", wantShort: "1.2.3", wantValid: true},
		{version: "1.2.3+01", wantShort: "1.2.3", wantValid: true},
		{version: "1.2.3-01", wantValid: false},
		{version: "1.2.3-rc.01", wantValid: false},
	}

	for _, tc := range cases {
		t.Run(tc.version, func(t *testing.T) {
			t.Parallel()

			isolatedDesktop := filepath.Join(t.TempDir(), "desktop")
			if err := os.MkdirAll(filepath.Join(isolatedDesktop, "scripts"), 0o755); err != nil {
				t.Fatalf("mkdir scripts: %v", err)
			}
			isolatedScript := filepath.Join(isolatedDesktop, "scripts", "build-macos.sh")
			if err := os.WriteFile(isolatedScript, scriptBytes, 0o755); err != nil {
				t.Fatalf("write build-macos.sh: %v", err)
			}
			if err := os.WriteFile(filepath.Join(isolatedDesktop, "THIRD_PARTY_NOTICES"), noticesBytes, 0o600); err != nil {
				t.Fatalf("write THIRD_PARTY_NOTICES: %v", err)
			}
			if err := os.WriteFile(filepath.Join(isolatedDesktop, "VERSION"), []byte(tc.version+"\n"), 0o600); err != nil {
				t.Fatalf("write VERSION: %v", err)
			}

			goGot, goErr := ReadDesktopVersion(isolatedDesktop)
			cmd := exec.Command("/bin/bash", isolatedScript, "--print-version")
			cmd.Env = []string{"PATH=/usr/bin:/bin"}
			shOut, shErr := cmd.CombinedOutput()

			if !tc.wantValid {
				if goErr == nil {
					t.Errorf("ReadDesktopVersion(%q) = %q, want SemVer error", tc.version, goGot)
				}
				if shErr == nil {
					t.Errorf("build-macos.sh --print-version accepted invalid SemVer %q:\n%s", tc.version, shOut)
				}
				return
			}

			if goErr != nil {
				t.Fatalf("ReadDesktopVersion(%q) unexpected error: %v", tc.version, goErr)
			}
			if goGot != tc.version {
				t.Fatalf("ReadDesktopVersion(%q) = %q, want %q", tc.version, goGot, tc.version)
			}
			if shErr != nil {
				t.Fatalf("build-macos.sh --print-version rejected valid SemVer %q: %v\n%s", tc.version, shErr, shOut)
			}
			wantOut := "PRODUCT_VERSION=" + tc.version + "\nSHORT_VERSION=" + tc.wantShort
			if gotOut := strings.TrimSpace(string(shOut)); gotOut != wantOut {
				t.Fatalf("build-macos.sh --print-version(%q) = %q, want %q", tc.version, gotOut, wantOut)
			}
		})
	}
}

func TestDesktopVersionAndBuildScriptConsistency(t *testing.T) {
	desktopDir := desktopDirPath(t)

	desktopVersion, err := ReadDesktopVersion(desktopDir)
	if err != nil {
		t.Fatalf("ReadDesktopVersion: %v", err)
	}
	wantShort, err := ShortBundleVersion(desktopVersion)
	if err != nil {
		t.Fatalf("ShortBundleVersion(%q): %v", desktopVersion, err)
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
		t.Fatalf("apps/desktop/mygo.json must not hardcode version (version derives from apps/desktop/VERSION)")
	}
	if cfg["name"] != ProductionAppName {
		t.Fatalf("mygo.json name = %v, want %q", cfg["name"], ProductionAppName)
	}
	if cfg["identifier"] != ProductionBundleID {
		t.Fatalf("mygo.json identifier = %v, want %q", cfg["identifier"], ProductionBundleID)
	}

	// Verify build-macos.sh --print-version parses under macOS /bin/bash and matches apps/desktop/VERSION.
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
	if kv["PRODUCT_VERSION"] != desktopVersion {
		t.Fatalf("build-macos.sh PRODUCT_VERSION = %q, want apps/desktop/VERSION %q", kv["PRODUCT_VERSION"], desktopVersion)
	}
	if kv["SHORT_VERSION"] != wantShort {
		t.Fatalf("build-macos.sh SHORT_VERSION = %q, want %q", kv["SHORT_VERSION"], wantShort)
	}

	// Verify build-macos.sh --print-version works in an isolated directory without root package.json or node.
	isolatedDesktop := filepath.Join(t.TempDir(), "standalone-desktop")
	if err := os.MkdirAll(filepath.Join(isolatedDesktop, "scripts"), 0o755); err != nil {
		t.Fatalf("mkdir isolated scripts: %v", err)
	}
	scriptBytes, err := os.ReadFile(scriptPath)
	if err != nil {
		t.Fatalf("read build-macos.sh: %v", err)
	}
	versionBytes, err := os.ReadFile(filepath.Join(desktopDir, "VERSION"))
	if err != nil {
		t.Fatalf("read VERSION: %v", err)
	}
	noticesBytes, err := os.ReadFile(filepath.Join(desktopDir, "THIRD_PARTY_NOTICES"))
	if err != nil {
		t.Fatalf("read THIRD_PARTY_NOTICES: %v", err)
	}
	isolatedScript := filepath.Join(isolatedDesktop, "scripts", "build-macos.sh")
	if err := os.WriteFile(isolatedScript, scriptBytes, 0o755); err != nil {
		t.Fatalf("write isolated build-macos.sh: %v", err)
	}
	if err := os.WriteFile(filepath.Join(isolatedDesktop, "VERSION"), versionBytes, 0o600); err != nil {
		t.Fatalf("write isolated VERSION: %v", err)
	}
	if err := os.WriteFile(filepath.Join(isolatedDesktop, "THIRD_PARTY_NOTICES"), noticesBytes, 0o600); err != nil {
		t.Fatalf("write isolated THIRD_PARTY_NOTICES: %v", err)
	}
	isolatedCmd := exec.Command("/bin/bash", isolatedScript, "--print-version")
	isolatedCmd.Env = []string{"PATH=/usr/bin:/bin"}
	isolatedOut, err := isolatedCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("isolated build-macos.sh --print-version failed: %v\n%s", err, isolatedOut)
	}
	wantOut := "PRODUCT_VERSION=" + desktopVersion + "\nSHORT_VERSION=" + wantShort
	if strings.TrimSpace(string(isolatedOut)) != wantOut {
		t.Fatalf("isolated build-macos.sh --print-version = %q, want %q", strings.TrimSpace(string(isolatedOut)), wantOut)
	}
}

func TestBuildScriptRejectsUninjectedVersionAndAcceptsInjectedBinary(t *testing.T) {
	desktopDir := desktopDirPath(t)
	desktopVersion, err := ReadDesktopVersion(desktopDir)
	if err != nil {
		t.Fatalf("ReadDesktopVersion: %v", err)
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

	// 2. Positive test: a binary compiled with exact desktop VERSION injection passes verification.
	injectedBin := filepath.Join(tmpDir, "postperch-injected")
	ldflags := "-X github.com/LoTwT/postperch/apps/desktop/internal/buildinfo.ProductVersion=" + desktopVersion +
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

	// 2b. Relative path passed to --verify-binary from a working directory OUTSIDE apps/desktop must succeed.
	verifyRel := exec.Command("/bin/bash", scriptPath, "--verify-binary", "./"+filepath.Base(injectedBin))
	verifyRel.Dir = tmpDir
	if out, err := verifyRel.CombinedOutput(); err != nil {
		t.Fatalf("expected --verify-binary to accept relative path from outside desktopDir: %v\n%s", err, out)
	}

	// 2c. Reject comma-separated multi-target --platform and empty --verify-binary argument.
	multiPlat := exec.Command("/bin/bash", scriptPath, "--platform", "darwin/arm64,darwin/amd64", "--verify-binary", injectedBin)
	if out, err := multiPlat.CombinedOutput(); err == nil {
		t.Fatalf("expected --platform with comma-separated targets to be rejected:\n%s", out)
	}
	emptyVerify := exec.Command("/bin/bash", scriptPath, "--verify-binary", "")
	if out, err := emptyVerify.CombinedOutput(); err == nil {
		t.Fatalf("expected empty --verify-binary argument to be rejected:\n%s", out)
	}

	// 2d. Reject production verification of a binary built with -tags postperch_dev.
	devBin := filepath.Join(tmpDir, "postperch-dev-tag")
	buildDev := exec.Command("go", "build", "-tags", "postperch_dev", "-ldflags", ldflags, "-o", devBin, "./cmd/postperch")
	buildDev.Dir = desktopDir
	buildDev.Env = append(os.Environ(), "CGO_ENABLED=0", "GOTOOLCHAIN=auto")
	if out, err := buildDev.CombinedOutput(); err != nil {
		t.Fatalf("build postperch_dev binary: %v\n%s", err, out)
	}
	verifyDev := exec.Command("/bin/bash", scriptPath, "--verify-binary", devBin)
	if out, err := verifyDev.CombinedOutput(); err == nil {
		t.Fatalf("expected --verify-binary to reject postperch_dev binary:\n%s", out)
	}

	// 2e. Reject production verification of a binary built with CGO_ENABLED=1.
	cgoBin := filepath.Join(tmpDir, "postperch-cgo1")
	buildCGO := exec.Command("go", "build", "-ldflags", ldflags, "-o", cgoBin, "./cmd/postperch")
	buildCGO.Dir = desktopDir
	buildCGO.Env = append(os.Environ(), "CGO_ENABLED=1", "GOTOOLCHAIN=auto")
	if out, err := buildCGO.CombinedOutput(); err != nil {
		t.Fatalf("build CGO_ENABLED=1 binary: %v\n%s", err, out)
	}
	verifyCGO := exec.Command("/bin/bash", scriptPath, "--verify-binary", cgoBin)
	if out, err := verifyCGO.CombinedOutput(); err == nil {
		t.Fatalf("expected --verify-binary to reject CGO_ENABLED=1 binary:\n%s", out)
	}

	// 3. Cross-architecture negative & positive tests: simulate a misspelled ProductVersion
	//    symbol even while mygo.packageVersion carries the exact version string.
	crossArch := "amd64"
	if runtime.GOARCH == "amd64" {
		crossArch = "arm64"
	}
	crossPlatform := "darwin/" + crossArch
	stampedVal := versionStampPrefix + desktopVersion

	crossMisspelledBin := filepath.Join(tmpDir, "postperch-cross-misspelled")
	badCrossLDFlags := "-s -w -X github.com/LoTwT/postperch/apps/desktop/internal/buildinfo.ProductVersoin=" + stampedVal +
		" -X github.com/egoist/mygo.packageVersion=" + desktopVersion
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
		" -X github.com/egoist/mygo.packageVersion=" + desktopVersion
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
	desktopDir := desktopDirPath(t)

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

	goModVersion := readGoModVersion(t, filepath.Join(desktopDir, "go.mod"))

	// Verify key upstream embedded data/code notices required by desktop.md §7.2 are present.
	for _, required := range []string{
		"go" + goModVersion,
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

func readGoModVersion(t *testing.T, goModPath string) string {
	t.Helper()
	raw, err := os.ReadFile(goModPath)
	if err != nil {
		t.Fatalf("read go.mod: %v", err)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "go" {
			return fields[1]
		}
	}
	t.Fatalf("go.mod at %s missing 'go <version>' directive", goModPath)
	return ""
}
