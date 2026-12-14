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
}
