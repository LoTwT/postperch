package plugins

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/secrets"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type funcSecretProvider func(ctx context.Context, instanceID, secretRef string) (string, error)

func (f funcSecretProvider) GetSecret(ctx context.Context, instanceID, secretRef string) (string, error) {
	return f(ctx, instanceID, secretRef)
}

func makeJSONResponse(req *http.Request, status int, body string, headers map[string]string) *http.Response {
	h := make(http.Header)
	h.Set("Content-Type", "application/json")
	for k, v := range headers {
		h.Set(k, v)
	}
	return &http.Response{
		StatusCode: status,
		Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header:     h,
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}
}

func makeGzipResponse(t *testing.T, req *http.Request, status int, body string) *http.Response {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write([]byte(body)); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	h := make(http.Header)
	h.Set("Content-Type", "application/json")
	h.Set("Content-Encoding", "gzip")
	return &http.Response{
		StatusCode: status,
		Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header:     h,
		Body:       io.NopCloser(bytes.NewReader(buf.Bytes())),
		Request:    req,
	}
}

func githubManifestWithBinding(hosts []string, binding AuthBinding) *Manifest {
	return &Manifest{
		SchemaVersion: SupportedManifestVersion,
		ID:            "postperch.github-source",
		Name:          "GitHub Source",
		Version:       "1.0.0",
		Role:          RoleSource,
		EntryLang:     EntryLangJS,
		Permissions: ManifestPermissions{
			Network: NetworkPermissions{
				Hosts: hosts,
			},
			Secrets:      []string{"github_pat"},
			AuthBindings: []AuthBinding{binding},
		},
	}
}

func validGitHubRepoBinding() AuthBinding {
	return AuthBinding{
		SecretRef:          "github_pat",
		RepoConfigKey:      "repos",
		RepoStreams:        []string{"releases", "issues", "pulls", "issues"},
		Optional:           true,
		RequirePublicOnly:  true,
		Scheme:             "https",
		Host:               "api.github.com",
		Methods:            []string{"GET"},
		DisallowQueryExact: true,
		AllowedQueryParams: []string{"state", "sort", "direction", "per_page", "since", "page", "after", "before", "cursor"},
		HeaderName:         "Authorization",
		HeaderTemplate:     "Bearer {{secret}}",
	}
}

func TestRepoConfigKeyManifestValidation(t *testing.T) {
	// Valid manifest parses, normalizes port to 443, deduplicates/sorts repo_streams.
	validRaw, err := json.Marshal(githubManifestWithBinding([]string{"API.GitHub.com"}, validGitHubRepoBinding()))
	if err != nil {
		t.Fatalf("marshal valid manifest: %v", err)
	}
	parsed, err := ParseManifestJSON(validRaw)
	if err != nil {
		t.Fatalf("expected valid repo_config_key manifest to parse, got %v", err)
	}
	b := parsed.Permissions.AuthBindings[0]
	if b.Port != "443" {
		t.Fatalf("expected normalized port 443, got %q", b.Port)
	}
	wantStreams := []string{"issues", "pulls", "releases"}
	if !slices.Equal(b.RepoStreams, wantStreams) {
		t.Fatalf("expected sorted unique repo_streams %v, got %v", wantStreams, b.RepoStreams)
	}
	if !b.Optional || !b.RequirePublicOnly || !b.DisallowQueryExact {
		t.Fatalf("expected Optional/RequirePublicOnly/DisallowQueryExact to be preserved: %+v", b)
	}

	// Explicit port "443" also passes.
	explicitPort := validGitHubRepoBinding()
	explicitPort.Port = "443"
	rawExplicit, _ := json.Marshal(githubManifestWithBinding([]string{"api.github.com"}, explicitPort))
	if _, err := ParseManifestJSON(rawExplicit); err != nil {
		t.Fatalf("expected explicit port 443 to pass, got %v", err)
	}

	// Negative matrix.
	type negCase struct {
		name  string
		hosts []string
		extra func(*Manifest, *AuthBinding)
	}
	cases := []negCase{
		{
			name:  "mutually_exclusive_with_from_config_key",
			hosts: []string{"api.github.com"},
			extra: func(m *Manifest, b *AuthBinding) {
				m.Permissions.Network.DeriveHostsFromConfig = []string{"endpoint"}
				b.FromConfigKey = "endpoint"
			},
		},
		{
			name:  "mutually_exclusive_with_exact_paths",
			hosts: []string{"api.github.com"},
			extra: func(_ *Manifest, b *AuthBinding) { b.ExactPaths = []string{"/repos/a/b"} },
		},
		{
			name:  "mutually_exclusive_with_path_prefix",
			hosts: []string{"api.github.com"},
			extra: func(_ *Manifest, b *AuthBinding) { b.PathPrefix = "/repos/a/b/issues" },
		},
		{
			name:  "mutually_exclusive_with_path_prefixes",
			hosts: []string{"api.github.com"},
			extra: func(_ *Manifest, b *AuthBinding) { b.PathPrefixes = []string{"/repos/a/b/issues"} },
		},
		{
			name:  "non_https_scheme",
			hosts: []string{"api.github.com"},
			extra: func(_ *Manifest, b *AuthBinding) { b.Scheme = "http" },
		},
		{
			name:  "non_github_host",
			hosts: []string{"api.github.com", "github.example.com"},
			extra: func(_ *Manifest, b *AuthBinding) { b.Host = "github.example.com" },
		},
		{
			name:  "host_not_in_network_hosts",
			hosts: []string{"example.com"},
		},
		{
			name:  "wildcard_github_host_not_exact_allowlist",
			hosts: []string{"*.github.com"},
		},
		{
			name:  "non_443_port",
			hosts: []string{"api.github.com"},
			extra: func(_ *Manifest, b *AuthBinding) { b.Port = "8443" },
		},
		{
			name:  "post_method_disallowed",
			hosts: []string{"api.github.com"},
			extra: func(_ *Manifest, b *AuthBinding) { b.Methods = []string{"POST"} },
		},
		{
			name:  "extra_method_disallowed",
			hosts: []string{"api.github.com"},
			extra: func(_ *Manifest, b *AuthBinding) { b.Methods = []string{"GET", "POST"} },
		},
		{
			name:  "disallow_query_exact_false",
			hosts: []string{"api.github.com"},
			extra: func(_ *Manifest, b *AuthBinding) { b.DisallowQueryExact = false },
		},
		{
			name:  "require_public_only_false",
			hosts: []string{"api.github.com"},
			extra: func(_ *Manifest, b *AuthBinding) { b.RequirePublicOnly = false },
		},
		{
			name:  "empty_repo_streams",
			hosts: []string{"api.github.com"},
			extra: func(_ *Manifest, b *AuthBinding) { b.RepoStreams = nil },
		},
		{
			name:  "disallowed_stream_contents",
			hosts: []string{"api.github.com"},
			extra: func(_ *Manifest, b *AuthBinding) { b.RepoStreams = []string{"issues", "contents"} },
		},
		{
			name:  "disallowed_stream_tags",
			hosts: []string{"api.github.com"},
			extra: func(_ *Manifest, b *AuthBinding) { b.RepoStreams = []string{"tags"} },
		},
		{
			name:  "disallowed_stream_uppercase",
			hosts: []string{"api.github.com"},
			extra: func(_ *Manifest, b *AuthBinding) { b.RepoStreams = []string{"Issues"} },
		},
		{
			name:  "empty_allowed_query_params",
			hosts: []string{"api.github.com"},
			extra: func(_ *Manifest, b *AuthBinding) { b.AllowedQueryParams = nil },
		},
		{
			name:  "repo_streams_without_repo_config_key",
			hosts: []string{"api.github.com"},
			extra: func(_ *Manifest, b *AuthBinding) {
				b.RepoConfigKey = ""
				b.ExactPaths = []string{"/repos/octo/demo"}
				b.RepoStreams = []string{"issues"}
			},
		},
		{
			name:  "from_config_key_with_require_public_only",
			hosts: []string{"api.github.com"},
			extra: func(m *Manifest, b *AuthBinding) {
				m.Permissions.Network.DeriveHostsFromConfig = []string{"webhook_url"}
				*b = AuthBinding{
					SecretRef:         "github_pat",
					FromConfigKey:     "webhook_url",
					RequirePublicOnly: true,
					Methods:           []string{"POST"},
					HeaderName:        "Authorization",
					HeaderTemplate:    "Bearer {{secret}}",
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := validGitHubRepoBinding()
			m := githubManifestWithBinding(tc.hosts, b)
			if tc.extra != nil {
				tc.extra(m, &m.Permissions.AuthBindings[0])
			}
			raw, err := json.Marshal(m)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			if _, err := ParseManifestJSON(raw); !errors.Is(err, ErrManifestInvalid) {
				t.Fatalf("%s: expected ErrManifestInvalid, got %v", tc.name, err)
			}
		})
	}
}

func TestRepoConfigKeyResolveAndApprovalLifecycle(t *testing.T) {
	src := []byte(`/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.github-source",
  "name": "GitHub Source",
  "version": "1.0.0",
  "role": "source",
  "entry_lang": "js",
  "permissions": {
    "network": {
      "hosts": ["api.github.com"]
    },
    "secrets": ["github_pat"],
    "auth_bindings": [
      {
        "secret_ref": "github_pat",
        "repo_config_key": "repos",
        "repo_streams": ["releases", "issues", "pulls"],
        "optional": true,
        "require_public_only": true,
        "scheme": "https",
        "host": "api.github.com",
        "methods": ["GET"],
        "disallow_query_on_exact": true,
        "allowed_query_params": ["state", "sort", "direction", "per_page", "since", "page", "after", "before", "cursor"],
        "header_name": "Authorization",
        "header_template": "Bearer {{secret}}"
      }
    ]
  }
}
*/
export function sync() { return { committed: 0 }; }
`)

	m, err := ParseEmbeddedManifest(src)
	if err != nil {
		t.Fatalf("ParseEmbeddedManifest: %v", err)
	}

	// 1. Single string config value works.
	staticB, derivedSingle, err := ResolveAuthBindings(m, map[string]any{"repos": "LoTwT/PostPerch"})
	if err != nil {
		t.Fatalf("ResolveAuthBindings(string): %v", err)
	}
	if len(staticB) != 0 || len(derivedSingle) != 1 {
		t.Fatalf("expected 0 static & 1 derived binding, got static=%d derived=%d", len(staticB), len(derivedSingle))
	}
	gotSingle := derivedSingle[0]
	if !slices.Equal(gotSingle.ExactPaths, []string{"/repos/lotwt/postperch"}) ||
		!slices.Equal(gotSingle.PathPrefixes, []string{
			"/repos/lotwt/postperch/issues",
			"/repos/lotwt/postperch/pulls",
			"/repos/lotwt/postperch/releases",
		}) ||
		!gotSingle.Optional || !gotSingle.RequirePublicOnly || !gotSingle.DisallowQueryExact ||
		gotSingle.Scheme != "https" || gotSingle.Host != "api.github.com" || gotSingle.Port != "443" ||
		gotSingle.SecretRef != "github_pat" || gotSingle.HeaderName != "Authorization" || gotSingle.HeaderTemplate != "Bearer {{secret}}" {
		t.Fatalf("unexpected derived single binding: %+v", gotSingle)
	}

	// 2. Multi-repo []string & []any deduplicate case-insensitively and sort deterministically.
	_, derivedMulti, err := ResolveAuthBindings(m, map[string]any{
		"repos": []any{"Octo/Hello", "octo/hello", "Org-1/.github", "Alice/App.js"},
	})
	if err != nil {
		t.Fatalf("ResolveAuthBindings(multi): %v", err)
	}
	if len(derivedMulti) != 3 {
		t.Fatalf("expected 3 deduplicated derived bindings, got %d: %+v", len(derivedMulti), derivedMulti)
	}
	wantExactOrder := []string{"/repos/alice/app.js", "/repos/octo/hello", "/repos/org-1/.github"}
	for i, want := range wantExactOrder {
		if !slices.Equal(derivedMulti[i].ExactPaths, []string{want}) {
			t.Fatalf("derived[%d].ExactPaths = %v, want [%s]", i, derivedMulti[i].ExactPaths, want)
		}
	}

	// Empty slice / nil / missing key produce 0 bindings without error.
	for _, emptyCfg := range []map[string]any{nil, {}, {"repos": nil}, {"repos": []string{}}, {"repos": []any{}}} {
		_, d, err := ResolveAuthBindings(m, emptyCfg)
		if err != nil || len(d) != 0 {
			t.Fatalf("empty config %#v: expected 0 bindings & nil err, got len=%d err=%v", emptyCfg, len(d), err)
		}
	}

	// 3. Invalid <owner>/<repo> formats are strictly rejected.
	invalidRepos := []any{
		"",
		" ",
		" octo/hello",
		"octo/hello ",
		"octo/he llo",
		"octo\t/hello",
		"onlyowner",
		"/octo/hello",
		"octo/hello/",
		"octo/hello/extra",
		"../secret",
		"octo/..",
		"octo/.",
		"octo/a..b",
		"octo/repo%2fissues",
		"octo/repo?state=all",
		"octo/repo#frag",
		"octo\\repo",
		"-octo/hello",
		"octo-/hello",
		"bad_owner/hello",
		"octo/bad$repo",
		strings.Repeat("a", 40) + "/repo",
		"octo/" + strings.Repeat("b", 101),
		[]any{123},
	}
	for _, bad := range invalidRepos {
		cfg := map[string]any{"repos": bad}
		if s, ok := bad.(string); ok {
			cfg = map[string]any{"repos": []string{s}}
		}
		if _, _, err := ResolveAuthBindings(m, cfg); !errors.Is(err, ErrManifestInvalid) {
			t.Fatalf("expected ErrManifestInvalid for repo %#v, got %v", bad, err)
		}
	}

	// 4. Approval lifecycle: add repo triggers re-approval; remove repo revokes authorization.
	cfgOne := map[string]any{"repos": []string{"Octo/Alpha"}}
	approval1, err := NewApprovalRecord(m, src, cfgOne, time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("NewApprovalRecord: %v", err)
	}
	// Case-variant of already-approved repo passes without re-approval.
	if err := VerifyApproval(m, src, map[string]any{"repos": []string{"octo/alpha"}}, approval1); err != nil {
		t.Fatalf("VerifyApproval case-variant failed: %v", err)
	}
	// Adding a second repo fails until approved.
	cfgTwo := map[string]any{"repos": []string{"octo/alpha", "octo/beta"}}
	if err := VerifyApproval(m, src, cfgTwo, approval1); !errors.Is(err, ErrApprovalRequired) || !errors.Is(err, ErrDerivedHostNotAuthorized) {
		t.Fatalf("expected ErrApprovalRequired+ErrDerivedHostNotAuthorized on added repo, got %v", err)
	}
	// Approving derived targets authorizes both repos.
	approval2, err := UpdateApprovalDerivedTargets(m, src, cfgTwo, approval1, time.Date(2026, 12, 15, 1, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("UpdateApprovalDerivedTargets(add beta): %v", err)
	}
	if err := VerifyApproval(m, src, cfgTwo, approval2); err != nil {
		t.Fatalf("VerifyApproval(cfgTwo, approval2): %v", err)
	}
	// Removing octo/beta revokes its derived binding in approval3.
	approval3, err := UpdateApprovalDerivedTargets(m, src, cfgOne, approval2, time.Date(2026, 12, 15, 2, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("UpdateApprovalDerivedTargets(remove beta): %v", err)
	}
	if len(approval3.ApprovedDerivedAuthBinding) != 1 || !slices.Equal(approval3.ApprovedDerivedAuthBinding[0].ExactPaths, []string{"/repos/octo/alpha"}) {
		t.Fatalf("expected only octo/alpha in approval3, got %+v", approval3.ApprovedDerivedAuthBinding)
	}
	if err := VerifyApproval(m, src, cfgTwo, approval3); !errors.Is(err, ErrApprovalRequired) || !errors.Is(err, ErrDerivedHostNotAuthorized) {
		t.Fatalf("re-adding revoked repo octo/beta must require re-approval, got %v", err)
	}

	// 5. Permission expansion checks for new AuthBinding fields + cloneManifestPermissions deep copy.
	cloned := cloneManifestPermissions(m.Permissions)
	cloned.AuthBindings[0].RepoStreams[0] = "mutated"
	if m.Permissions.AuthBindings[0].RepoStreams[0] == "mutated" {
		t.Fatalf("cloneManifestPermissions did not deep-copy RepoStreams")
	}

	t.Run("expand_repo_streams_rejected", func(t *testing.T) {
		approvedPerms := cloneManifestPermissions(m.Permissions)
		approvedPerms.AuthBindings[0].RepoStreams = []string{"issues", "pulls"}
		if _, expanded := checkPermissionsExpanded(approvedPerms, m.Permissions); !expanded {
			t.Fatalf("expected adding releases stream to be flagged as permission expansion")
		}
	})
	t.Run("weaken_require_public_only_rejected", func(t *testing.T) {
		approvedPerms := cloneManifestPermissions(m.Permissions)
		currentPerms := cloneManifestPermissions(m.Permissions)
		currentPerms.AuthBindings[0].RequirePublicOnly = false
		if _, expanded := checkPermissionsExpanded(approvedPerms, currentPerms); !expanded {
			t.Fatalf("expected weakening require_public_only=true->false to be flagged as permission expansion")
		}
	})
	t.Run("change_optional_rejected", func(t *testing.T) {
		approvedPerms := cloneManifestPermissions(m.Permissions)
		currentPerms := cloneManifestPermissions(m.Permissions)
		currentPerms.AuthBindings[0].Optional = false
		if _, expanded := checkPermissionsExpanded(approvedPerms, currentPerms); !expanded {
			t.Fatalf("expected changing optional flag to be flagged as permission expansion")
		}
	})
	t.Run("change_repo_config_key_rejected", func(t *testing.T) {
		approvedPerms := cloneManifestPermissions(m.Permissions)
		currentPerms := cloneManifestPermissions(m.Permissions)
		currentPerms.AuthBindings[0].RepoConfigKey = "other_repos"
		if _, expanded := checkPermissionsExpanded(approvedPerms, currentPerms); !expanded {
			t.Fatalf("expected changing repo_config_key to be flagged as permission expansion")
		}
	})
}

func TestOptionalCredentialsThreeStatesAndRequiredFailClosed(t *testing.T) {
	pat := "ghp_optional_test_secret_9876543210"
	backendErr := errors.New("keychain locked: errSecInteractionNotAllowed")

	newGuard := func(optional bool, provider SecretProvider) (*NetworkGuard, *atomic.Int64, *string, *sync.Mutex) {
		t.Helper()
		var hits atomic.Int64
		var mu sync.Mutex
		var gotAuth string
		transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			hits.Add(1)
			mu.Lock()
			gotAuth = req.Header.Get("Authorization")
			mu.Unlock()
			return makeJSONResponse(req, http.StatusOK, fmt.Sprintf(`{"echo":"%s"}`, req.Header.Get("Authorization")), nil), nil
		})
		g, err := NewNetworkGuard(NetworkPolicy{
			InstanceID:      "inst-opt",
			AllowedHosts:    []string{"api.github.com"},
			DeclaredSecrets: []string{"github_pat"},
			AuthBindings: []AuthBinding{
				{
					SecretRef:      "github_pat",
					Optional:       optional,
					Scheme:         "https",
					Host:           "api.github.com",
					Port:           "443",
					Methods:        []string{"GET"},
					ExactPaths:     []string{"/public/check"},
					HeaderName:     "Authorization",
					HeaderTemplate: "Bearer {{secret}}",
				},
			},
			SecretProvider: provider,
			BaseTransport:  transport,
		})
		if err != nil {
			t.Fatalf("NewNetworkGuard: %v", err)
		}
		return g, &hits, &gotAuth, &mu
	}

	// 1. Optional=true + ErrSecretNotFound (plugins sentinel) -> anonymous request proceeds without Authorization header.
	t.Run("optional_true_not_found_allows_anonymous", func(t *testing.T) {
		g, hits, gotAuth, mu := newGuard(true, MapSecretProvider{})
		resp, err := g.Client().Get("https://api.github.com/public/check")
		if err != nil {
			t.Fatalf("expected anonymous request to succeed, got %v", err)
		}
		defer resp.Body.Close()
		if hits.Load() != 1 {
			t.Fatalf("expected 1 upstream hit, got %d", hits.Load())
		}
		mu.Lock()
		auth := *gotAuth
		mu.Unlock()
		if auth != "" {
			t.Fatalf("expected empty Authorization header in anonymous mode, got %q", auth)
		}
	})

	// 1b. Optional=true + secrets.ErrSecretNotFound -> anonymous request also proceeds.
	t.Run("optional_true_secrets_pkg_not_found_allows_anonymous", func(t *testing.T) {
		g, hits, gotAuth, mu := newGuard(true, funcSecretProvider(func(context.Context, string, string) (string, error) {
			return "", secrets.ErrSecretNotFound
		}))
		resp, err := g.Client().Get("https://api.github.com/public/check")
		if err != nil {
			t.Fatalf("expected anonymous request to succeed for secrets.ErrSecretNotFound, got %v", err)
		}
		defer resp.Body.Close()
		if hits.Load() != 1 {
			t.Fatalf("expected 1 upstream hit, got %d", hits.Load())
		}
		mu.Lock()
		auth := *gotAuth
		mu.Unlock()
		if auth != "" {
			t.Fatalf("expected empty Authorization header, got %q", auth)
		}
	})

	// 2. Optional=true + configured secret -> injects Authorization header AND redacts echoed secret.
	t.Run("optional_true_with_secret_injects_and_redacts", func(t *testing.T) {
		g, hits, gotAuth, mu := newGuard(true, MapSecretProvider{"github_pat": pat})
		resp, err := g.Client().Get("https://api.github.com/public/check")
		if err != nil {
			t.Fatalf("expected authenticated request to succeed, got %v", err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if hits.Load() != 1 {
			t.Fatalf("expected 1 upstream hit, got %d", hits.Load())
		}
		mu.Lock()
		auth := *gotAuth
		mu.Unlock()
		if auth != "Bearer "+pat {
			t.Fatalf("expected injected Authorization header, got %q", auth)
		}
		if strings.Contains(string(body), pat) {
			t.Fatalf("response body leaked PAT: %s", string(body))
		}
	})

	// 3. Optional=true + backend failure (NOT ErrSecretNotFound) -> fail-closed with 0 upstream hits.
	t.Run("optional_true_backend_failure_fail_closed", func(t *testing.T) {
		g, hits, _, _ := newGuard(true, funcSecretProvider(func(context.Context, string, string) (string, error) {
			return "", backendErr
		}))
		_, err := g.Client().Get("https://api.github.com/public/check")
		if !errors.Is(err, ErrSecretNotAuthorized) || !errors.Is(err, backendErr) {
			t.Fatalf("expected fail-closed ErrSecretNotAuthorized wrapping backendErr, got %v", err)
		}
		if hits.Load() != 0 {
			t.Fatalf("expected 0 upstream hits on backend failure, got %d", hits.Load())
		}
	})

	// 4. Optional=true + nil SecretProvider -> fail-closed with 0 upstream hits.
	t.Run("optional_true_nil_provider_fail_closed", func(t *testing.T) {
		g, hits, _, _ := newGuard(true, nil)
		_, err := g.Client().Get("https://api.github.com/public/check")
		if !errors.Is(err, ErrSecretNotAuthorized) {
			t.Fatalf("expected ErrSecretNotAuthorized for nil SecretProvider, got %v", err)
		}
		if hits.Load() != 0 {
			t.Fatalf("expected 0 upstream hits, got %d", hits.Load())
		}
	})

	// 5. Optional=false (default) + ErrSecretNotFound -> fail-closed with 0 upstream hits.
	t.Run("optional_false_not_found_fail_closed", func(t *testing.T) {
		g, hits, _, _ := newGuard(false, MapSecretProvider{})
		_, err := g.Client().Get("https://api.github.com/public/check")
		if !errors.Is(err, ErrSecretNotAuthorized) || !errors.Is(err, ErrSecretNotFound) {
			t.Fatalf("expected ErrSecretNotAuthorized+ErrSecretNotFound for Optional=false, got %v", err)
		}
		if hits.Load() != 0 {
			t.Fatalf("expected 0 upstream hits, got %d", hits.Load())
		}
	})
}

func TestPublicRepoRuntimeStateMachineAndAutoDerivation(t *testing.T) {
	pat := "ghp_public_state_machine_secret_42"

	src := `/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.github-state-machine",
  "name": "GitHub State Machine",
  "version": "1.0.0",
  "role": "source",
  "entry_lang": "js",
  "permissions": {
    "network": {
      "hosts": ["api.github.com"],
      "allow_public_redirects": false
    },
    "secrets": ["github_pat"],
    "auth_bindings": [
      {
        "secret_ref": "github_pat",
        "repo_config_key": "repos",
        "repo_streams": ["issues", "pulls", "releases"],
        "optional": true,
        "require_public_only": true,
        "scheme": "https",
        "host": "api.github.com",
        "methods": ["GET"],
        "disallow_query_on_exact": true,
        "allowed_query_params": ["state", "sort", "direction", "per_page", "since", "page", "after", "before", "cursor"],
        "header_name": "Authorization",
        "header_template": "Bearer {{secret}}"
      }
    ]
  }
}
*/
export function httpReq(urlStr, method) {
  const r = host.http.request({ url: urlStr, method: method || "GET" });
  return { status: r.status, body: r.body };
}

export async function fetchReq(urlStr) {
  const r = await fetch(urlStr);
  return { status: r.status, body: await r.text() };
}

export function verifyThenStream(metaURL, streamURLs) {
  const meta = host.http.request({ url: metaURL });
  const results = [];
  for (const u of streamURLs) {
    const r = host.http.request({ url: u });
    results.push({ url: u, status: r.status, body: r.body });
  }
  return { metaStatus: meta.status, results };
}

export function verifyThenRevokeThenStream(metaURL1, metaURL2, streamURL) {
  const m1 = host.http.request({ url: metaURL1 });
  let m2Status = 0;
  let m2Err = "";
  try {
    const m2 = host.http.request({ url: metaURL2 });
    m2Status = m2.status;
  } catch (e) {
    m2Err = String(e && e.message ? e.message : e);
  }
  // Must fail with ErrRepoNotVerifiedPublic (uncaught so Go caller verifies sentinel!)
  const s = host.http.request({ url: streamURL });
  return { m1: m1.status, m2Status, m2Err, streamStatus: s.status };
}
`

	var (
		mu             sync.Mutex
		metaResponder  func(req *http.Request) *http.Response
		upstreamHits   int
		lastAuthHeader string
	)
	resetHits := func() {
		mu.Lock()
		upstreamHits = 0
		lastAuthHeader = ""
		mu.Unlock()
	}
	getHits := func() (int, string) {
		mu.Lock()
		defer mu.Unlock()
		return upstreamHits, lastAuthHeader
	}

	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		upstreamHits++
		lastAuthHeader = req.Header.Get("Authorization")
		responder := metaResponder
		mu.Unlock()

		lower := strings.ToLower(req.URL.Path)
		if lower == "/repos/lotwt/postperch" {
			return responder(req), nil
		}
		return makeJSONResponse(req, http.StatusOK, fmt.Sprintf(`{"path":%q,"auth_present":%v,"echo":%q}`,
			req.URL.Path, req.Header.Get("Authorization") != "", req.Header.Get("Authorization")), nil), nil
	})

	sb := buildApprovedSandbox(t, src, map[string]any{"repos": []string{"LoTwT/PostPerch"}}, func(o *SandboxOptions) {
		o.SecretProvider = MapSecretProvider{"github_pat": pat}
		o.BaseTransport = transport
	})

	// 1. Unverified state: stream paths (/repos/<o>/<r>/<stream> and /repositories/<id>/<stream>)
	// and unsafe paths MUST be blocked pre-send with ErrRepoNotVerifiedPublic (0 upstream hits).
	unverifiedBlocked := []string{
		"https://api.github.com/repos/LoTwT/PostPerch/issues?state=all",
		"https://api.github.com/repos/lotwt/postperch/pulls?page=1",
		"https://api.github.com/repos/lotwt/postperch/releases?per_page=10",
		"https://api.github.com/repositories/4242/issues?state=all",
		"https://api.github.com/repositories/4242/pulls",
		"https://api.github.com/repositories/4242/releases?per_page=5",
		"https://api.github.com/repos/LoTwT/PostPerch?foo=bar",
		"https://api.github.com/repos/other/repo/issues",
		"https://api.github.com/repos/lotwt/postperch/../other/issues",
		"https://api.github.com/repos/lotwt/postperch/%2e%2e/other/issues",
		"https://api.github.com/repos/lotwt/postperch//issues",
	}
	assertUnverifiedBlocked := func(hook string, u string) {
		t.Helper()
		resetHits()
		var err error
		if hook == "httpReq" {
			_, err = sb.Call(context.Background(), "httpReq", u, "GET")
		} else {
			_, err = sb.Call(context.Background(), "fetchReq", u)
		}
		if !errors.Is(err, ErrRepoNotVerifiedPublic) {
			t.Fatalf("unverified %s(%s): expected ErrRepoNotVerifiedPublic, got %v", hook, u, err)
		}
		phase, mayHaveSent := ClassifyNetworkError(err)
		if phase != PhaseDomainDenied || mayHaveSent {
			t.Fatalf("unverified %s(%s): expected phase=%s mayHaveSent=false, got phase=%s mayHaveSent=%v", hook, u, PhaseDomainDenied, phase, mayHaveSent)
		}
		if hits, _ := getHits(); hits != 0 {
			t.Fatalf("unverified %s(%s): expected 0 upstream hits, got %d", hook, u, hits)
		}
	}
	for _, u := range unverifiedBlocked {
		assertUnverifiedBlocked("httpReq", u)
	}

	// Same pre-send block through async fetch() for both repo-name and numeric-ID stream paths.
	unverifiedFetchPaths := []string{
		"https://api.github.com/repos/LoTwT/PostPerch/issues?state=all",
		"https://api.github.com/repos/lotwt/postperch/pulls?page=1",
		"https://api.github.com/repos/lotwt/postperch/releases?per_page=10",
		"https://api.github.com/repositories/4242/issues?state=all",
		"https://api.github.com/repositories/4242/pulls",
		"https://api.github.com/repositories/4242/releases?per_page=5",
	}
	for _, u := range unverifiedFetchPaths {
		assertUnverifiedBlocked("fetchReq", u)
	}

	// 2. Successful 200 OK (gzip-compressed!) with mixed-case full_name & private:false
	// automatically unlocks repo streams AND derives /repositories/<id>/{issues,pulls,releases}.
	mu.Lock()
	metaResponder = func(req *http.Request) *http.Response {
		return makeGzipResponse(t, req, http.StatusOK, `{"id":4242,"full_name":"LoTwT/PostPerch","private":false}`)
	}
	mu.Unlock()

	resetHits()
	res, err := sb.Call(context.Background(), "verifyThenStream",
		"https://api.github.com/repos/LoTwT/PostPerch",
		[]string{
			"https://api.github.com/repos/LoTwT/PostPerch/issues?state=all&per_page=10",
			"https://api.github.com/repos/lotwt/postperch/pulls?state=all",
			"https://api.github.com/repositories/4242/issues?page=2",
			"https://api.github.com/repositories/4242/pulls?cursor=abc",
			"https://api.github.com/repositories/4242/releases?per_page=5",
		},
	)
	if err != nil {
		t.Fatalf("verifyThenStream failed: %v", err)
	}
	resMap := res.(map[string]any)
	results := resMap["results"].([]any)
	if len(results) != 5 {
		t.Fatalf("expected 5 stream results, got %d", len(results))
	}
	for i, item := range results {
		entry := item.(map[string]any)
		body := entry["body"].(string)
		if !strings.Contains(body, `"auth_present":true`) {
			t.Fatalf("stream[%d] expected injected PAT, got body=%s", i, body)
		}
		if strings.Contains(body, pat) {
			t.Fatalf("stream[%d] leaked PAT in redacted body: %s", i, body)
		}
	}
	if hits, _ := getHits(); hits != 6 {
		t.Fatalf("expected 6 upstream hits (1 metadata + 5 streams), got %d", hits)
	}

	// Verify derived binding inherited Optional, RequirePublicOnly, and all 3 streams.
	ng := sb.NetworkGuard()
	ng.mu.RLock()
	derived, hasDerived := ng.derivedBindings["https://api.github.com:443/repos/lotwt/postperch"]
	verified := ng.verifiedPublic["https://api.github.com:443/repos/lotwt/postperch"]
	ng.mu.RUnlock()
	if !hasDerived || !verified {
		t.Fatalf("expected verifiedPublic=true and derived binding after metadata 200, got verified=%v hasDerived=%v", verified, hasDerived)
	}
	wantDerivedPrefixes := []string{"/repositories/4242/issues", "/repositories/4242/pulls", "/repositories/4242/releases"}
	if !derived.Optional || !derived.RequirePublicOnly || !slices.Equal(derived.PathPrefixes, wantDerivedPrefixes) {
		t.Fatalf("unexpected auto-derived binding: %+v", derived)
	}

	// 3. Next Sandbox.Call MUST reset verifiedPublic & RequirePublicOnly derived bindings!
	resetHits()
	if _, err := sb.Call(context.Background(), "httpReq", "https://api.github.com/repos/lotwt/postperch/issues", "GET"); !errors.Is(err, ErrRepoNotVerifiedPublic) {
		t.Fatalf("next Call without fresh metadata check must reject /repos stream with ErrRepoNotVerifiedPublic, got %v", err)
	}
	if _, err := sb.Call(context.Background(), "httpReq", "https://api.github.com/repositories/4242/issues", "GET"); !errors.Is(err, ErrRepoNotVerifiedPublic) {
		t.Fatalf("next Call without fresh metadata check must reject /repositories/<id> stream with ErrRepoNotVerifiedPublic, got %v", err)
	}
	if hits, _ := getHits(); hits != 0 {
		t.Fatalf("next Call pre-send resets must yield 0 upstream hits, got %d", hits)
	}

	// 4. Foreign repo ID rejected even AFTER lotwt/postperch (4242) is verified in the same Call!
	resetHits()
	if _, err := sb.Call(context.Background(), "verifyThenStream",
		"https://api.github.com/repos/LoTwT/PostPerch",
		[]string{"https://api.github.com/repositories/9999/issues"},
	); !errors.Is(err, ErrRepoNotVerifiedPublic) {
		t.Fatalf("foreign repo_id 9999 must be rejected with ErrRepoNotVerifiedPublic, got %v", err)
	}
	if hits, _ := getHits(); hits != 1 {
		t.Fatalf("expected only 1 upstream hit (metadata) and 0 hits for foreign repo_id, got %d", hits)
	}

	// 5. Immediate revocation matrix within the same Call:
	// First metadata call succeeds (200 private:false, id=4242); second metadata call returns
	// private:true / missing private / null / non-bool / invalid JSON / wrong full_name / 401/403/404/410/451 / 301.
	// Subsequent stream call (both /repos/<o>/<r>/issues and /repositories/4242/issues) MUST fail with
	// ErrRepoNotVerifiedPublic and 0 additional upstream hits!
	revokeCases := []struct {
		name          string
		secondResp    func(*http.Request) *http.Response
		directMetaErr error // if non-nil, calling metadata directly returns this error
	}{
		{
			name: "private_true",
			secondResp: func(r *http.Request) *http.Response {
				return makeJSONResponse(r, 200, `{"id":4242,"full_name":"LoTwT/PostPerch","private":true}`, nil)
			},
			directMetaErr: ErrRepoPrivateForbidden,
		},
		{
			name: "private_missing",
			secondResp: func(r *http.Request) *http.Response {
				return makeJSONResponse(r, 200, `{"id":4242,"full_name":"LoTwT/PostPerch"}`, nil)
			},
			directMetaErr: ErrRepoPrivateForbidden,
		},
		{
			name: "private_null",
			secondResp: func(r *http.Request) *http.Response {
				return makeJSONResponse(r, 200, `{"id":4242,"full_name":"LoTwT/PostPerch","private":null}`, nil)
			},
			directMetaErr: ErrRepoPrivateForbidden,
		},
		{
			name: "private_string_false",
			secondResp: func(r *http.Request) *http.Response {
				return makeJSONResponse(r, 200, `{"id":4242,"full_name":"LoTwT/PostPerch","private":"false"}`, nil)
			},
			directMetaErr: ErrRepoPrivateForbidden,
		},
		{
			name:          "invalid_json",
			secondResp:    func(r *http.Request) *http.Response { return makeJSONResponse(r, 200, `<html>not json</html>`, nil) },
			directMetaErr: ErrRepoNotVerifiedPublic,
		},
		{
			name: "id_zero",
			secondResp: func(r *http.Request) *http.Response {
				return makeJSONResponse(r, 200, `{"id":0,"full_name":"LoTwT/PostPerch","private":false}`, nil)
			},
			directMetaErr: ErrRepoNotVerifiedPublic,
		},
		{
			name: "full_name_mismatch",
			secondResp: func(r *http.Request) *http.Response {
				return makeJSONResponse(r, 200, `{"id":4242,"full_name":"other/repo","private":false}`, nil)
			},
			directMetaErr: ErrRepoNotVerifiedPublic,
		},
		{
			name: "http_401",
			secondResp: func(r *http.Request) *http.Response {
				return makeJSONResponse(r, 401, `{"message":"Bad credentials"}`, nil)
			},
		},
		{
			name: "http_403",
			secondResp: func(r *http.Request) *http.Response {
				return makeJSONResponse(r, 403, `{"message":"API rate limit exceeded"}`, map[string]string{"X-RateLimit-Remaining": "0"})
			},
		},
		{
			name:       "http_404",
			secondResp: func(r *http.Request) *http.Response { return makeJSONResponse(r, 404, `{"message":"Not Found"}`, nil) },
		},
		{
			name:       "http_410",
			secondResp: func(r *http.Request) *http.Response { return makeJSONResponse(r, 410, `{"message":"Gone"}`, nil) },
		},
		{
			name: "http_451",
			secondResp: func(r *http.Request) *http.Response {
				return makeJSONResponse(r, 451, `{"message":"Unavailable For Legal Reasons"}`, nil)
			},
		},
		{
			name: "blocked_301_redirect",
			secondResp: func(r *http.Request) *http.Response {
				return makeJSONResponse(r, 301, ``, map[string]string{"Location": "https://api.github.com/repos/other/moved"})
			},
			directMetaErr: ErrRedirectBlocked,
		},
	}

	for _, tc := range revokeCases {
		for _, streamTarget := range []string{
			"https://api.github.com/repos/lotwt/postperch/issues",
			"https://api.github.com/repositories/4242/issues",
		} {
			t.Run(tc.name+"_"+streamTarget, func(t *testing.T) {
				var callNum atomic.Int32
				mu.Lock()
				metaResponder = func(req *http.Request) *http.Response {
					if callNum.Add(1) == 1 {
						return makeJSONResponse(req, http.StatusOK, `{"id":4242,"full_name":"LoTwT/PostPerch","private":false}`, nil)
					}
					return tc.secondResp(req)
				}
				mu.Unlock()

				resetHits()
				_, err := sb.Call(context.Background(), "verifyThenRevokeThenStream",
					"https://api.github.com/repos/LoTwT/PostPerch",
					"https://api.github.com/repos/LoTwT/PostPerch",
					streamTarget,
				)
				if !errors.Is(err, ErrRepoNotVerifiedPublic) {
					t.Fatalf("%s: expected ErrRepoNotVerifiedPublic after revocation, got %v", tc.name, err)
				}
				if hits, _ := getHits(); hits != 2 {
					t.Fatalf("%s: expected exactly 2 upstream hits (2 metadata calls, 0 stream hits), got %d", tc.name, hits)
				}
				ng.mu.RLock()
				_, stillDerived := ng.derivedBindings["https://api.github.com:443/repos/lotwt/postperch"]
				stillVerified := ng.verifiedPublic["https://api.github.com:443/repos/lotwt/postperch"]
				ng.mu.RUnlock()
				if stillDerived || stillVerified {
					t.Fatalf("%s: expected immediate revocation of derivedBindings & verifiedPublic, got derived=%v verified=%v", tc.name, stillDerived, stillVerified)
				}
			})
		}

		// Also verify direct metadata error sentinel when expected (e.g. private:true -> ErrRepoPrivateForbidden).
		if tc.directMetaErr != nil {
			t.Run(tc.name+"_direct_meta_error", func(t *testing.T) {
				mu.Lock()
				metaResponder = tc.secondResp
				mu.Unlock()
				_, err := sb.Call(context.Background(), "httpReq", "https://api.github.com/repos/LoTwT/PostPerch", "GET")
				if !errors.Is(err, tc.directMetaErr) {
					t.Fatalf("%s direct metadata call: expected %v, got %v", tc.name, tc.directMetaErr, err)
				}
			})
		}
	}
}

func TestRuntimeManifestLimitsWithinCeilingAndClamping(t *testing.T) {
	// 1. Direct helper matrix for duration, int64, and int limits.
	if got := resolveDurationLimit(0, 30*time.Second, DefaultRunTimeout, MaxRunTimeout); got != 30*time.Second {
		t.Fatalf("resolveDurationLimit(0, 30s) = %v, want 30s", got)
	}
	if got := resolveDurationLimit(0, 120*time.Second, DefaultRunTimeout, MaxRunTimeout); got != MaxRunTimeout {
		t.Fatalf("resolveDurationLimit(0, 120s) = %v, want %v", got, MaxRunTimeout)
	}
	if got := resolveDurationLimit(0, 0, DefaultRunTimeout, MaxRunTimeout); got != DefaultRunTimeout {
		t.Fatalf("resolveDurationLimit(0, 0) = %v, want %v", got, DefaultRunTimeout)
	}
	if got := resolveDurationLimit(10*time.Second, 30*time.Second, DefaultRunTimeout, MaxRunTimeout); got != 10*time.Second {
		t.Fatalf("resolveDurationLimit(10s, 30s) = %v, want 10s", got)
	}
	if got := resolveDurationLimit(45*time.Second, 30*time.Second, DefaultRunTimeout, MaxRunTimeout); got != 30*time.Second {
		t.Fatalf("resolveDurationLimit(45s, 30s) = %v, want 30s", got)
	}
	if got := resolveDurationLimit(90*time.Second, 0, DefaultRunTimeout, MaxRunTimeout); got != MaxRunTimeout {
		t.Fatalf("resolveDurationLimit(90s, 0) = %v, want %v", got, MaxRunTimeout)
	}

	if got := resolveInt64Limit(0, 5*1024*1024, DefaultMaxResponseBytes, MaxResponseBytesCeiling); got != 5*1024*1024 {
		t.Fatalf("resolveInt64Limit(0, 5MiB) = %d, want 5MiB", got)
	}
	if got := resolveInt64Limit(0, 32<<20, DefaultMaxResponseBytes, MaxResponseBytesCeiling); got != MaxResponseBytesCeiling {
		t.Fatalf("resolveInt64Limit(0, 32MiB) = %d, want ceiling %d", got, MaxResponseBytesCeiling)
	}
	if got := resolveInt64Limit(0, 0, DefaultMaxResponseBytes, MaxResponseBytesCeiling); got != DefaultMaxResponseBytes {
		t.Fatalf("resolveInt64Limit(0, 0) = %d, want default %d", got, DefaultMaxResponseBytes)
	}
	if got := resolveInt64Limit(2<<20, 5<<20, DefaultMaxResponseBytes, MaxResponseBytesCeiling); got != 2<<20 {
		t.Fatalf("resolveInt64Limit(2MiB, 5MiB) = %d, want 2MiB", got)
	}

	if got := resolveIntLimit(0, 3<<20, DefaultMaxReturnBytes, MaxReturnBytesCeiling); got != 3<<20 {
		t.Fatalf("resolveIntLimit(0, 3MiB) = %d, want 3MiB", got)
	}
	if got := resolveIntLimit(0, 10<<20, DefaultMaxReturnBytes, MaxReturnBytesCeiling); got != MaxReturnBytesCeiling {
		t.Fatalf("resolveIntLimit(0, 10MiB) = %d, want ceiling %d", got, MaxReturnBytesCeiling)
	}

	// 2. End-to-end Sandbox verification: manifest limits (30s, 5MiB response, 48MiB mem, 3MiB return) take effect
	// and a 4.5MiB response succeeds (exceeding DefaultMaxResponseBytes=4MiB, within manifest 5MiB).
	payload45MiB := strings.Repeat("a", 4*1024*1024+512*1024)
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return makeJSONResponse(req, http.StatusOK, payload45MiB, nil), nil
	})
	srcWithin := `/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.limits-within",
  "name": "Limits Within",
  "version": "1.0.0",
  "role": "source",
  "entry_lang": "js",
  "permissions": {
    "network": { "hosts": ["api.github.com"] }
  },
  "limits": {
    "run_timeout_ms": 30000,
    "memory_limit_bytes": 50331648,
    "max_response_bytes": 5242880,
    "max_return_bytes": 3145728
  }
}
*/
export function fetchBig() {
  const r = host.http.request({ url: "https://api.github.com/big" });
  return r.body.length;
}
`
	sb := buildApprovedSandbox(t, srcWithin, nil, func(o *SandboxOptions) {
		o.BaseTransport = transport
	})
	if sb.runTimeout != 30*time.Second {
		t.Fatalf("expected sandbox runTimeout=30s, got %v", sb.runTimeout)
	}
	if sb.memoryLimitBytes != 48<<20 {
		t.Fatalf("expected sandbox memoryLimitBytes=48MiB, got %d", sb.memoryLimitBytes)
	}
	if sb.maxReturnBytes != 3<<20 {
		t.Fatalf("expected sandbox maxReturnBytes=3MiB, got %d", sb.maxReturnBytes)
	}
	if sb.netGuard.maxResponseBytes != 5<<20 {
		t.Fatalf("expected netGuard maxResponseBytes=5MiB, got %d", sb.netGuard.maxResponseBytes)
	}
	gotLen, err := sb.Call(context.Background(), "fetchBig")
	if err != nil {
		t.Fatalf("expected 4.5MiB response to succeed under 5MiB manifest limit, got %v", err)
	}
	if int(gotLen.(int64)) != len(payload45MiB) {
		t.Fatalf("unexpected response length: got %v want %d", gotLen, len(payload45MiB))
	}

	// 3. Manifest limits above host ceiling are strictly clamped to ceilings.
	srcOver := `/* @postperch-manifest
{
  "schema_version": 1,
  "id": "postperch.limits-over",
  "name": "Limits Over",
  "version": "1.0.0",
  "role": "source",
  "entry_lang": "js",
  "permissions": { "network": {} },
  "limits": {
    "run_timeout_ms": 180000,
    "memory_limit_bytes": 134217728,
    "max_response_bytes": 67108864,
    "max_return_bytes": 16777216
  }
}
*/
export function ping() { return "ok"; }
`
	sbOver := buildApprovedSandbox(t, srcOver, nil, nil)
	if sbOver.runTimeout != MaxRunTimeout {
		t.Fatalf("expected clamped runTimeout=%v, got %v", MaxRunTimeout, sbOver.runTimeout)
	}
	if sbOver.memoryLimitBytes != MaxMemoryLimitBytes {
		t.Fatalf("expected clamped memoryLimitBytes=%d, got %d", MaxMemoryLimitBytes, sbOver.memoryLimitBytes)
	}
	if sbOver.netGuard.maxResponseBytes != MaxResponseBytesCeiling {
		t.Fatalf("expected clamped maxResponseBytes=%d, got %d", MaxResponseBytesCeiling, sbOver.netGuard.maxResponseBytes)
	}
	if sbOver.maxReturnBytes != MaxReturnBytesCeiling {
		t.Fatalf("expected clamped maxReturnBytes=%d, got %d", MaxReturnBytesCeiling, sbOver.maxReturnBytes)
	}
}

func TestBaseTransportPreservesOuterNetworkGuardSecurityLayers(t *testing.T) {
	pat := "ghp_base_transport_redaction_secret_99"
	var hits atomic.Int64

	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		hits.Add(1)
		switch req.URL.Path {
		case "/redirect":
			return makeJSONResponse(req, http.StatusFound, "", map[string]string{"Location": "https://api.github.com/other"}), nil
		case "/brotli":
			return makeJSONResponse(req, http.StatusOK, "compressed", map[string]string{"Content-Encoding": "br"}), nil
		case "/too-big":
			return makeJSONResponse(req, http.StatusOK, strings.Repeat("x", 4096), nil), nil
		case "/echo-secret":
			return makeJSONResponse(req, http.StatusOK, "leaked:"+pat, map[string]string{"X-Echo": "Bearer " + pat}), nil
		default:
			return makeJSONResponse(req, http.StatusOK, "ok", nil), nil
		}
	})

	g, err := NewNetworkGuard(NetworkPolicy{
		InstanceID:       "inst-bt",
		AllowedHosts:     []string{"api.github.com"},
		DeclaredSecrets:  []string{"github_pat"},
		MaxResponseBytes: 1024,
		AuthBindings: []AuthBinding{
			{
				SecretRef:      "github_pat",
				Scheme:         "https",
				Host:           "api.github.com",
				Port:           "443",
				Methods:        []string{"GET"},
				ExactPaths:     []string{"/echo-secret"},
				HeaderName:     "Authorization",
				HeaderTemplate: "Bearer {{secret}}",
			},
		},
		SecretProvider: MapSecretProvider{"github_pat": pat},
		BaseTransport:  transport,
	})
	if err != nil {
		t.Fatalf("NewNetworkGuard: %v", err)
	}

	// 1. AllowRequest still blocks undeclared host before BaseTransport is ever called.
	if _, err := g.Client().Get("https://evil.example.com/steal"); !errors.Is(err, ErrDomainDenied) {
		t.Fatalf("expected ErrDomainDenied for undeclared host, got %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("BaseTransport must NOT be called for denied host, got %d hits", hits.Load())
	}

	// 2. 3xx redirect still blocked.
	if _, err := g.Client().Get("https://api.github.com/redirect"); !errors.Is(err, ErrRedirectBlocked) {
		t.Fatalf("expected ErrRedirectBlocked, got %v", err)
	}

	// 3. R2-a unsupported encoding still blocked.
	if _, err := g.Client().Get("https://api.github.com/brotli"); !errors.Is(err, ErrUnsupportedEncoding) {
		t.Fatalf("expected ErrUnsupportedEncoding, got %v", err)
	}

	// 4. R2-a response byte ceiling still enforced.
	if _, err := g.Client().Get("https://api.github.com/too-big"); !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("expected ErrResponseTooLarge, got %v", err)
	}

	// 5. injectCredentials + Redactor still active.
	resp, err := g.Client().Get("https://api.github.com/echo-secret")
	if err != nil {
		t.Fatalf("echo-secret failed: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if strings.Contains(string(body), pat) {
		t.Fatalf("body leaked secret through BaseTransport: %s", string(body))
	}
	if strings.Contains(resp.Header.Get("X-Echo"), pat) {
		t.Fatalf("header leaked secret through BaseTransport: %s", resp.Header.Get("X-Echo"))
	}
}
