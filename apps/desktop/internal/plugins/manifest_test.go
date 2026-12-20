package plugins

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestParseEmbeddedManifestZeroExecution(t *testing.T) {
	// Body intentionally contains invalid JS syntax AND side-effect/infinite-loop code.
	// Static parsing MUST succeed without compiling or executing any JS.
	src := []byte(`#!/usr/bin/env postperch
// leading comment
/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.static-probe",
  "name": "Static Probe",
  "version": "1.2.3",
  "kind": "source",
  "entry_lang": "ts",
  "exports": ["sync"],
  "permissions": {
    "network": {
      "hosts": ["API.Example.com"],
      "derive_hosts_from_config": ["feed_urls"],
      "allow_public_redirects": true,
      "max_redirects": 3,
      "allow_loopback_config": false
    },
    "secrets": ["api_token"],
    "auth_bindings": [
      {
        "secret_ref": "api_token",
        "scheme": "https",
        "host": "api.example.com",
        "methods": ["get"],
        "exact_paths": ["/v1/meta"],
        "path_prefix": "/v1/items",
        "header_name": "Authorization",
        "header_template": "Bearer {{secret}}"
      }
    ],
    "crypto_hmac_secrets": ["api_token"]
  },
  "config_schema": {
    "type": "object",
    "properties": {
      "feed_urls": { "type": "array", "items": { "type": "string" } }
    }
  }
}
*/
while (true) { throw new Error("MUST NEVER EXECUTE"); }
export const broken = ((( syntax error !!! ;
`)

	m, err := ParseEmbeddedManifest(src)
	if err != nil {
		t.Fatalf("ParseEmbeddedManifest failed: %v", err)
	}
	if m.ID != "postperch.static-probe" {
		t.Fatalf("unexpected ID: %q", m.ID)
	}
	if m.Role != RoleSource {
		t.Fatalf("expected role %q, got %q", RoleSource, m.Role)
	}
	if m.EntryLang != EntryLangTS {
		t.Fatalf("expected entry_lang %q, got %q", EntryLangTS, m.EntryLang)
	}
	if len(m.Permissions.Network.Hosts) != 1 || m.Permissions.Network.Hosts[0] != "api.example.com" {
		t.Fatalf("expected normalized host api.example.com, got %v", m.Permissions.Network.Hosts)
	}
	if len(m.Permissions.AuthBindings) != 1 || m.Permissions.AuthBindings[0].Port != "443" {
		t.Fatalf("expected default port 443, got %+v", m.Permissions.AuthBindings)
	}
}

func TestParseManifestRejectsInvalidDeclarations(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{
			name: "missing header comment",
			raw:  `export function sync() { return 1; }`,
		},
		{
			name: "target with allow_public_redirects",
			raw: `/* @postperch-manifest
{"schema_version":1,"id":"t1","name":"T1","version":"1.0.0","role":"target","permissions":{"network":{"allow_public_redirects":true}}}
*/`,
		},
		{
			name: "undeclared auth secret_ref",
			raw: `/* @postperch-manifest
{"schema_version":1,"id":"s1","name":"S1","version":"1.0.0","role":"source","permissions":{"network":{"hosts":["a.com"]},"auth_bindings":[{"secret_ref":"missing","scheme":"https","host":"a.com","methods":["GET"],"exact_paths":["/x"],"header_name":"Authorization","header_template":"Bearer {{secret}}"}]}}
*/`,
		},
		{
			name: "path traversal in auth binding",
			raw: `/* @postperch-manifest
{"schema_version":1,"id":"s2","name":"S2","version":"1.0.0","role":"source","permissions":{"network":{"hosts":["a.com"]},"secrets":["k"],"auth_bindings":[{"secret_ref":"k","scheme":"https","host":"a.com","methods":["GET"],"exact_paths":["/a/../b"],"header_name":"Authorization","header_template":"Bearer {{secret}}"}]}}
*/`,
		},
		{
			name: "wildcard star host disallowed",
			raw: `/* @postperch-manifest
{"schema_version":1,"id":"s3","name":"S3","version":"1.0.0","role":"source","permissions":{"network":{"hosts":["*"]}}}
*/`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseEmbeddedManifest([]byte(tc.raw))
			if !errors.Is(err, ErrManifestInvalid) {
				t.Fatalf("expected ErrManifestInvalid, got %v", err)
			}
		})
	}
}

func TestVerifyApprovalArtifactHashAndPermissionExpansion(t *testing.T) {
	src := []byte(`/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.rss-test",
  "name": "RSS Test",
  "version": "1.0.0",
  "role": "source",
  "entry_lang": "js",
  "permissions": {
    "network": {
      "hosts": ["feeds.example.com"],
      "derive_hosts_from_config": ["feed_urls"],
      "allow_public_redirects": false,
      "max_redirects": 0,
      "allow_loopback_config": false
    },
    "secrets": ["tok"]
  }
}
*/
export function sync() { return { ok: true }; }
`)

	m, err := ParseEmbeddedManifest(src)
	if err != nil {
		t.Fatalf("ParseEmbeddedManifest: %v", err)
	}
	cfg := map[string]any{
		"feed_urls": []string{"https://blog.example.org/rss.xml"},
	}
	approval, err := NewApprovalRecord(m, src, cfg, time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("NewApprovalRecord: %v", err)
	}

	// 1. Exact match passes.
	if err := VerifyApproval(m, src, cfg, approval); err != nil {
		t.Fatalf("VerifyApproval valid case failed: %v", err)
	}

	// 2. Single-byte tampering fails with ErrArtifactHashMismatch.
	tampered := append([]byte(nil), src...)
	tampered = append(tampered, ' ')
	err = VerifyApproval(m, tampered, cfg, approval)
	if !errors.Is(err, ErrArtifactHashMismatch) || !errors.Is(err, ErrApprovalRequired) {
		t.Fatalf("expected ErrArtifactHashMismatch + ErrApprovalRequired, got %v", err)
	}

	// 3. Expanding static host fails with ErrPermissionExpanded.
	expandedHost := *m
	expandedHost.Permissions = cloneManifestPermissions(m.Permissions)
	expandedHost.Permissions.Network.Hosts = append(expandedHost.Permissions.Network.Hosts, "evil.example.com")
	if err := VerifyApproval(&expandedHost, src, cfg, approval); !errors.Is(err, ErrPermissionExpanded) {
		t.Fatalf("expected ErrPermissionExpanded for added host, got %v", err)
	}

	// 4. Enabling public redirects fails with ErrPermissionExpanded.
	expandedRedir := *m
	expandedRedir.Permissions = cloneManifestPermissions(m.Permissions)
	expandedRedir.Permissions.Network.AllowPublicRedirects = true
	if err := VerifyApproval(&expandedRedir, src, cfg, approval); !errors.Is(err, ErrPermissionExpanded) {
		t.Fatalf("expected ErrPermissionExpanded for public redirects, got %v", err)
	}

	// 5. Enabling loopback config fails with ErrPermissionExpanded.
	expandedLoop := *m
	expandedLoop.Permissions = cloneManifestPermissions(m.Permissions)
	expandedLoop.Permissions.Network.AllowLoopbackConfig = true
	if err := VerifyApproval(&expandedLoop, src, cfg, approval); !errors.Is(err, ErrPermissionExpanded) {
		t.Fatalf("expected ErrPermissionExpanded for loopback config, got %v", err)
	}

	// 6. Adding a secret fails with ErrPermissionExpanded.
	expandedSecret := *m
	expandedSecret.Permissions = cloneManifestPermissions(m.Permissions)
	expandedSecret.Permissions.Secrets = append(expandedSecret.Permissions.Secrets, "extra_secret")
	if err := VerifyApproval(&expandedSecret, src, cfg, approval); !errors.Is(err, ErrPermissionExpanded) {
		t.Fatalf("expected ErrPermissionExpanded for added secret, got %v", err)
	}

	// 6b. Adding crypto_hmac_secrets or auth_bindings or changing role fails with ErrPermissionExpanded.
	expandedHMAC := *m
	expandedHMAC.Permissions = cloneManifestPermissions(m.Permissions)
	expandedHMAC.Permissions.CryptoHMACSecrets = []string{"tok"}
	if err := VerifyApproval(&expandedHMAC, src, cfg, approval); !errors.Is(err, ErrPermissionExpanded) {
		t.Fatalf("expected ErrPermissionExpanded for added crypto_hmac_secrets, got %v", err)
	}

	changedRole := *m
	changedRole.Role = RoleTarget
	if err := VerifyApproval(&changedRole, src, cfg, approval); !errors.Is(err, ErrPermissionExpanded) {
		t.Fatalf("expected ErrPermissionExpanded for role change, got %v", err)
	}

	// 7. Adding a new config-derived domain fails with ErrDerivedHostNotAuthorized.
	newCfg := map[string]any{
		"feed_urls": []string{
			"https://blog.example.org/rss.xml",
			"https://unapproved.example.net/atom.xml",
		},
	}
	if err := VerifyApproval(m, src, newCfg, approval); !errors.Is(err, ErrDerivedHostNotAuthorized) {
		t.Fatalf("expected ErrDerivedHostNotAuthorized, got %v", err)
	}

	// 8. Adding a loopback URL when allow_loopback_config is false fails with ErrDerivedHostNotAuthorized.
	loopCfg := map[string]any{
		"feed_urls": []string{"http://127.0.0.1:9999/feed"},
	}
	if err := VerifyApproval(m, src, loopCfg, approval); !errors.Is(err, ErrDerivedHostNotAuthorized) {
		t.Fatalf("expected ErrDerivedHostNotAuthorized for loopback URL, got %v", err)
	}

	// 9. NewSandbox rejects tampered artifact before executing JS.
	_, err = NewSandbox(SandboxOptions{
		Manifest: m,
		Source:   tampered,
		Approval: approval,
		Config:   cfg,
	})
	if !errors.Is(err, ErrArtifactHashMismatch) {
		t.Fatalf("expected NewSandbox to reject tampered source with ErrArtifactHashMismatch, got %v", err)
	}

	// 10. Verify SHA-256 hash format is 64 lowercase hex characters.
	if len(approval.ArtifactHash) != 64 || strings.ToLower(approval.ArtifactHash) != approval.ArtifactHash {
		t.Fatalf("unexpected artifact hash format: %q", approval.ArtifactHash)
	}

	// 11. P0-2: Silent non-permission manifest tampering (limits, kind_labels, config_schema, exports)
	// without changing artifact bytes MUST fail with ErrApprovalRequired + ErrManifestHashMismatch.
	tamperedLimits := *m
	tamperedLimits.Limits.RunTimeoutMS = int(MaxRunTimeout / time.Millisecond)
	if err := VerifyApproval(&tamperedLimits, src, cfg, approval); !errors.Is(err, ErrApprovalRequired) || !errors.Is(err, ErrManifestHashMismatch) {
		t.Fatalf("expected ErrApprovalRequired+ErrManifestHashMismatch for limits tamper, got %v", err)
	}

	tamperedLabels := *m
	tamperedLabels.KindLabels = map[string]string{"article": "Tampered Label"}
	if err := VerifyApproval(&tamperedLabels, src, cfg, approval); !errors.Is(err, ErrApprovalRequired) || !errors.Is(err, ErrManifestHashMismatch) {
		t.Fatalf("expected ErrApprovalRequired+ErrManifestHashMismatch for kind_labels tamper, got %v", err)
	}

	tamperedSchema := *m
	tamperedSchema.ConfigSchema = json.RawMessage(`{"type":"object","properties":{"feed_urls":{"type":"array"}}}`)
	if err := VerifyApproval(&tamperedSchema, src, cfg, approval); !errors.Is(err, ErrApprovalRequired) || !errors.Is(err, ErrManifestHashMismatch) {
		t.Fatalf("expected ErrApprovalRequired+ErrManifestHashMismatch for config_schema tamper, got %v", err)
	}
}

func TestR2ConfigDerivedPathLosslessNormalizationPreventsAuthBypass(t *testing.T) {
	src := []byte(`/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.r2-path-lossless",
  "name": "R2 Path Lossless",
  "version": "1.0.0",
  "role": "target",
  "entry_lang": "js",
  "permissions": {
    "network": {
      "derive_hosts_from_config": ["webhook_url"],
      "allow_loopback_config": true
    },
    "secrets": ["webhook_token"],
    "auth_bindings": [
      {
        "secret_ref": "webhook_token",
        "from_config_key": "webhook_url",
        "methods": ["POST"],
        "header_name": "Authorization",
        "header_template": "Bearer {{secret}}"
      }
    ]
  }
}
*/
export async function deliver() { return { outcome: "delivered", receipt: { ok: true } }; }
`)

	m, err := ParseEmbeddedManifest(src)
	if err != nil {
		t.Fatalf("ParseEmbeddedManifest: %v", err)
	}

	// Authorize exact URL ending with percent-encoded trailing space "/b%20".
	origCfg := map[string]any{"webhook_url": "http://127.0.0.1:45678/b%20"}
	approval, err := NewApprovalRecord(m, src, origCfg, time.Now().UTC())
	if err != nil {
		t.Fatalf("NewApprovalRecord: %v", err)
	}
	if len(approval.ApprovedDerivedAuthBinding) != 1 || len(approval.ApprovedDerivedAuthBinding[0].ExactPaths) != 1 {
		t.Fatalf("unexpected ApprovedDerivedAuthBinding: %+v", approval.ApprovedDerivedAuthBinding)
	}
	if got := approval.ApprovedDerivedAuthBinding[0].ExactPaths[0]; got != "/b " {
		t.Fatalf("R2: expected lossless exact path \"/b \", got %q", got)
	}

	// Re-verifying with the exact approved URL must pass.
	if err := VerifyApproval(m, src, origCfg, approval); err != nil {
		t.Fatalf("VerifyApproval(origCfg) failed: %v", err)
	}

	// Changing URL to "/b" (without trailing space) MUST be rejected without re-approval!
	trimmedCfg := map[string]any{"webhook_url": "http://127.0.0.1:45678/b"}
	if err := VerifyApproval(m, src, trimmedCfg, approval); !errors.Is(err, ErrDerivedHostNotAuthorized) || !errors.Is(err, ErrApprovalRequired) {
		t.Fatalf("R2 violation: changing /b%%20 to /b must fail with ErrDerivedHostNotAuthorized + ErrApprovalRequired, got %v", err)
	}

	// Unencoded trailing whitespace in config URL must also be rejected rather than silently trimmed.
	rawSpaceCfg := map[string]any{"webhook_url": "http://127.0.0.1:45678/b "}
	if _, _, err := ResolveAuthBindings(m, rawSpaceCfg); !errors.Is(err, ErrManifestInvalid) {
		t.Fatalf("R2: expected ErrManifestInvalid for raw trailing whitespace in URL, got %v", err)
	}
}

func TestPreviewDerivedTargetsCanonicalFingerprintN1(t *testing.T) {
	baseManifest := func() *Manifest {
		return &Manifest{
			SchemaVersion: SupportedManifestVersion,
			ID:            "postperch.n1-test",
			Name:          "N1 Test",
			Version:       "1.0.0",
			Role:          RoleTarget,
			EntryLang:     EntryLangTS,
			Permissions: ManifestPermissions{
				Network: NetworkPermissions{
					Hosts:                 []string{"api.github.com"},
					DeriveHostsFromConfig: []string{"webhook_url"},
					AllowLoopbackConfig:   true,
				},
				Secrets: []string{"webhook_token"},
				AuthBindings: []AuthBinding{
					{
						SecretRef:          "webhook_token",
						FromConfigKey:      "webhook_url",
						Methods:            []string{"post", "GET"},
						AllowedQueryParams: []string{"b", "a"},
						HeaderName:         "Authorization",
						HeaderTemplate:     "Bearer {{secret}}",
					},
				},
			},
		}
	}

	// Unnormalized vs already-normalized manifest must produce the exact same SHA-256 fingerprint
	// and PreviewDerivedTargets must never mutate the caller's Manifest slices.
	unnorm := baseManifest()
	unnorm.Permissions.Network.Hosts = []string{"API.GITHUB.COM "}
	unnorm.Permissions.AuthBindings[0].SecretRef = " webhook_token "
	normCopy := baseManifest()
	normCopy.normalize()

	cfgA := map[string]any{"webhook_url": []string{"http://127.0.0.1:45001/hook", "https://Example.COM/a"}}
	cfgAReordered := map[string]any{"webhook_url": []string{"https://example.com/a", "http://127.0.0.1:45001/hook"}}

	prevUnnorm, err := PreviewDerivedTargets(unnorm, cfgA)
	if err != nil {
		t.Fatalf("PreviewDerivedTargets(unnorm): %v", err)
	}
	if unnorm.Permissions.Network.Hosts[0] != "API.GITHUB.COM " {
		t.Fatalf("PreviewDerivedTargets mutated caller manifest Hosts: %v", unnorm.Permissions.Network.Hosts)
	}
	prevNorm, err := PreviewDerivedTargets(normCopy, cfgAReordered)
	if err != nil {
		t.Fatalf("PreviewDerivedTargets(norm): %v", err)
	}
	if len(prevUnnorm.Fingerprint) != 64 {
		t.Fatalf("expected 64-char SHA-256 hex fingerprint, got %q", prevUnnorm.Fingerprint)
	}
	if prevUnnorm.Fingerprint != prevNorm.Fingerprint {
		t.Fatalf("expected identical canonical fingerprint across unnormalized/reordered inputs: %s vs %s", prevUnnorm.Fingerprint, prevNorm.Fingerprint)
	}

	// Changing ANY boundary (path, loopback port, method, query param, Optional, DisallowQueryExact)
	// MUST produce a distinct fingerprint.
	variants := []struct {
		name   string
		mutate func(m *Manifest, cfg map[string]any)
	}{
		{
			name: "different_path",
			mutate: func(_ *Manifest, cfg map[string]any) {
				cfg["webhook_url"] = []string{"http://127.0.0.1:45001/hook2", "https://example.com/a"}
			},
		},
		{
			name: "different_loopback_port",
			mutate: func(_ *Manifest, cfg map[string]any) {
				cfg["webhook_url"] = []string{"http://127.0.0.1:45002/hook", "https://example.com/a"}
			},
		},
		{
			name: "different_method",
			mutate: func(m *Manifest, _ map[string]any) {
				m.Permissions.AuthBindings[0].Methods = []string{"POST"}
			},
		},
		{
			name: "different_query_params",
			mutate: func(m *Manifest, _ map[string]any) {
				m.Permissions.AuthBindings[0].AllowedQueryParams = []string{"a", "b", "c"}
			},
		},
		{
			name: "optional_toggled",
			mutate: func(m *Manifest, _ map[string]any) {
				m.Permissions.AuthBindings[0].Optional = true
			},
		},
		{
			name: "disallow_query_toggled",
			mutate: func(m *Manifest, _ map[string]any) {
				m.Permissions.AuthBindings[0].DisallowQueryExact = true
			},
		},
	}
	seen := map[string]string{prevNorm.Fingerprint: "base"}
	for _, v := range variants {
		m := baseManifest()
		cfg := map[string]any{"webhook_url": []string{"http://127.0.0.1:45001/hook", "https://example.com/a"}}
		v.mutate(m, cfg)
		got, err := PreviewDerivedTargets(m, cfg)
		if err != nil {
			t.Fatalf("variant %s: %v", v.name, err)
		}
		if prevName, dup := seen[got.Fingerprint]; dup {
			t.Fatalf("fingerprint collision between %s and %s: %s", prevName, v.name, got.Fingerprint)
		}
		seen[got.Fingerprint] = v.name
	}

	// Verify RepoConfigKey / RequirePublicOnly / RepoStreams boundaries as well.
	repoManifest := func(optional bool, streams []string) *Manifest {
		return &Manifest{
			SchemaVersion: SupportedManifestVersion,
			ID:            "postperch.n1-repo",
			Name:          "N1 Repo",
			Version:       "1.0.0",
			Role:          RoleSource,
			EntryLang:     EntryLangTS,
			Permissions: ManifestPermissions{
				Network: NetworkPermissions{Hosts: []string{"api.github.com"}},
				Secrets: []string{"github_pat"},
				AuthBindings: []AuthBinding{
					{
						SecretRef:          "github_pat",
						RepoConfigKey:      "repos",
						RepoStreams:        streams,
						Optional:           optional,
						RequirePublicOnly:  true,
						Scheme:             "https",
						Host:               "api.github.com",
						Port:               "443",
						Methods:            []string{"GET"},
						DisallowQueryExact: true,
						AllowedQueryParams: []string{"per_page"},
						HeaderName:         "Authorization",
						HeaderTemplate:     "Bearer {{secret}}",
					},
				},
			},
		}
	}
	repoCfg := map[string]any{"repos": []string{"LoTwT/PostPerch"}}
	fpRepoBase, err := ComputeDerivedTargetsFingerprint(repoManifest(true, []string{"issues", "pulls"}), repoCfg)
	if err != nil {
		t.Fatalf("repo base fp: %v", err)
	}
	fpRepoRequired, err := ComputeDerivedTargetsFingerprint(repoManifest(false, []string{"issues", "pulls"}), repoCfg)
	if err != nil {
		t.Fatalf("repo required fp: %v", err)
	}
	fpRepoStreams, err := ComputeDerivedTargetsFingerprint(repoManifest(true, []string{"issues", "pulls", "releases"}), repoCfg)
	if err != nil {
		t.Fatalf("repo streams fp: %v", err)
	}
	if fpRepoBase == fpRepoRequired || fpRepoBase == fpRepoStreams || fpRepoRequired == fpRepoStreams {
		t.Fatalf("expected distinct repo fingerprints: base=%s required=%s streams=%s", fpRepoBase, fpRepoRequired, fpRepoStreams)
	}
}

func TestManifestKindLabelsValidationAndPermissionsIsolation(t *testing.T) {
	t.Parallel()

	// 1. Valid source manifest with kind_labels parses cleanly via JSON and embedded header.
	validSrc := []byte(`/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.custom-source",
  "name": "Custom Source",
  "version": "1.0.0",
  "role": "source",
  "entry": "custom.ts",
  "entry_lang": "ts",
  "exports": ["sync"],
  "kind_labels": {
    "custom.alert": "告警",
    "custom.digest": "日报"
  },
  "permissions": {
    "network": { "hosts": ["example.com"] }
  }
}
*/
export function sync() {}
`)
	m, err := ParseEmbeddedManifest(validSrc)
	if err != nil {
		t.Fatalf("ParseEmbeddedManifest(valid kind_labels): %v", err)
	}
	if m.KindLabels["custom.alert"] != "告警" || m.KindLabels["custom.digest"] != "日报" {
		t.Fatalf("unexpected parsed KindLabels: %#v", m.KindLabels)
	}

	// KindLabels is purely presentational and must not expand permissions.
	mNoLabels := *m
	mNoLabels.KindLabels = nil
	if reason, expanded := checkPermissionsExpanded(mNoLabels.Permissions, m.Permissions); expanded {
		t.Fatalf("kind_labels must not expand permissions: %s", reason)
	}

	// Empty kind_labels on target plugin is allowed, non-empty is rejected.
	targetEmptyJSON := []byte(`{
		"schema_version": 1,
		"id": "postperch.tgt-empty",
		"name": "Target Empty",
		"version": "1.0.0",
		"role": "target",
		"kind_labels": {},
		"permissions": {"network": {"hosts": ["hooks.example.com"]}}
	}`)
	if _, err := ParseManifestJSON(targetEmptyJSON); err != nil {
		t.Fatalf("target with empty kind_labels should succeed, got %v", err)
	}

	targetNonEmptyJSON := []byte(`{
		"schema_version": 1,
		"id": "postperch.tgt-bad",
		"name": "Target Bad",
		"version": "1.0.0",
		"role": "target",
		"kind_labels": {"a": "A"},
		"permissions": {"network": {"hosts": ["hooks.example.com"]}}
	}`)
	if _, err := ParseManifestJSON(targetNonEmptyJSON); !errors.Is(err, ErrManifestInvalid) {
		t.Fatalf("target with non-empty kind_labels err = %v, want ErrManifestInvalid", err)
	}

	// Exactly 32 entries with max 128-byte key and max 64-rune label succeeds.
	maxLabels := make(map[string]string, MaxManifestKindLabels)
	for i := 0; i < MaxManifestKindLabels; i++ {
		key := fmt.Sprintf("k%02d.%s", i, strings.Repeat("a", MaxManifestKindKeyBytes-4))
		maxLabels[key] = strings.Repeat("标", MaxManifestKindLabelRunes)
	}
	okMax := Manifest{
		SchemaVersion: SupportedManifestVersion,
		ID:            "postperch.max-kinds",
		Name:          "Max Kinds",
		Version:       "1.0.0",
		Role:          RoleSource,
		EntryLang:     EntryLangTS,
		KindLabels:    maxLabels,
	}
	if err := okMax.Validate(); err != nil {
		t.Fatalf("exact boundary kind_labels failed: %v", err)
	}

	// 33 entries rejected.
	tooMany := make(map[string]string, MaxManifestKindLabels+1)
	for i := 0; i <= MaxManifestKindLabels; i++ {
		tooMany[fmt.Sprintf("k.%02d", i)] = "Label"
	}
	badTooMany := okMax
	badTooMany.KindLabels = tooMany
	if err := badTooMany.Validate(); !errors.Is(err, ErrManifestInvalid) {
		t.Fatalf("33 kind_labels err = %v, want ErrManifestInvalid", err)
	}

	// Invalid key & label table.
	badCases := []struct {
		name   string
		labels map[string]string
	}{
		{name: "empty_key", labels: map[string]string{"": "Label"}},
		{name: "leading_space_key", labels: map[string]string{" github.issue": "Issue"}},
		{name: "trailing_space_key", labels: map[string]string{"github.issue ": "Issue"}},
		{name: "nul_in_key", labels: map[string]string{"github\x00issue": "Issue"}},
		{name: "ctrl_in_key", labels: map[string]string{"github\nissue": "Issue"}},
		{name: "del_in_key", labels: map[string]string{"github\x7fissue": "Issue"}},
		{name: "key_too_long_bytes", labels: map[string]string{strings.Repeat("a", MaxManifestKindKeyBytes+1): "Issue"}},
		{name: "key_utf8_over_128_bytes", labels: map[string]string{strings.Repeat("中", 43): "Issue"}}, // 129 bytes
		{name: "empty_label", labels: map[string]string{"github.issue": ""}},
		{name: "whitespace_only_label", labels: map[string]string{"github.issue": "   "}},
		{name: "nul_in_label", labels: map[string]string{"github.issue": "Iss\x00ue"}},
		{name: "ctrl_in_label", labels: map[string]string{"github.issue": "Iss\nue"}},
		{name: "esc_in_label", labels: map[string]string{"github.issue": "Iss\x1bue"}},
		{name: "label_too_long_runes", labels: map[string]string{"github.issue": strings.Repeat("标", MaxManifestKindLabelRunes+1)}},
	}
	for _, tc := range badCases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cand := okMax
			cand.KindLabels = tc.labels
			if err := cand.Validate(); !errors.Is(err, ErrManifestInvalid) {
				t.Fatalf("Validate(%s) err = %v, want ErrManifestInvalid", tc.name, err)
			}
			// Also verify ParseManifestJSON rejects it end-to-end.
			rawLabels, err := json.Marshal(tc.labels)
			if err != nil {
				t.Fatalf("marshal labels: %v", err)
			}
			raw := fmt.Sprintf(`{"schema_version":1,"id":"postperch.bad","name":"Bad","version":"1.0.0","role":"source","kind_labels":%s,"permissions":{"network":{"hosts":["example.com"]}}}`, string(rawLabels))
			if _, err := ParseManifestJSON([]byte(raw)); !errors.Is(err, ErrManifestInvalid) {
				t.Fatalf("ParseManifestJSON(%s) err = %v, want ErrManifestInvalid", tc.name, err)
			}
		})
	}
}
