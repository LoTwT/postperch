package official

import (
	_ "embed"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/LoTwT/postperch/apps/desktop/internal/plugins"
)

const (
	maxCatalogIDLen       = 128
	maxCatalogFilenameLen = 128
)

var (
	// ErrCatalogItemNotFound indicates a requested plugin ID does not exist in the catalog.
	ErrCatalogItemNotFound = errors.New("official catalog: plugin not found")
	// ErrCatalogItemInvalid indicates a catalog entry failed static validation.
	ErrCatalogItemInvalid = errors.New("official catalog: invalid item")
)

// CatalogItem describes one immutable, read-only official single-file plugin entry.
// Installing a CatalogItem NEVER bypasses PreviewArtifact or user authorization.
type CatalogItem struct {
	ID             string             `json:"id"`
	Name           string             `json:"name"`
	Version        string             `json:"version"`
	Role           plugins.PluginRole `json:"role"`
	Summary        string             `json:"summary"`
	EntryFilename  string             `json:"entry_filename"`
	SourceBytes    []byte             `json:"-"`
	ArtifactSHA256 string             `json:"artifact_sha256"`
	ManifestHash   string             `json:"manifest_hash"`
	Manifest       plugins.Manifest   `json:"manifest"`
}

// Clone returns a deep copy of the catalog item so callers cannot mutate shared catalog bytes.
func (c CatalogItem) Clone() CatalogItem {
	cp := c
	if len(c.SourceBytes) > 0 {
		cp.SourceBytes = append([]byte(nil), c.SourceBytes...)
	}
	cp.Manifest = cloneManifest(c.Manifest)
	return cp
}

// Catalog holds an immutable, read-only index of official single-file plugins.
type Catalog struct {
	order []string
	items map[string]CatalogItem
}

// SourceDef defines raw inputs for constructing a validated CatalogItem from embedded bytes.
type SourceDef struct {
	Summary       string
	EntryFilename string
	SourceBytes   []byte
}

// NewCatalogItem statically parses the embedded manifest from sourceBytes without executing any
// JS/TS code, computes ArtifactSHA256 and ManifestHash, and validates all path-safety invariants.
func NewCatalogItem(summary, entryFilename string, sourceBytes []byte) (CatalogItem, error) {
	if len(sourceBytes) == 0 {
		return CatalogItem{}, fmt.Errorf("%w: source bytes must not be empty", ErrCatalogItemInvalid)
	}
	entryFilename = strings.TrimSpace(entryFilename)
	if err := ValidateEntryFilename(entryFilename); err != nil {
		return CatalogItem{}, fmt.Errorf("%w: %v", ErrCatalogItemInvalid, err)
	}

	rawCopy := append([]byte(nil), sourceBytes...)
	manifest, err := plugins.ParseEmbeddedManifest(rawCopy)
	if err != nil {
		return CatalogItem{}, fmt.Errorf("%w: parse embedded manifest: %w", ErrCatalogItemInvalid, err)
	}
	if err := ValidatePluginID(manifest.ID); err != nil {
		return CatalogItem{}, fmt.Errorf("%w: %v", ErrCatalogItemInvalid, err)
	}
	if manifest.Entry != "" && manifest.Entry != entryFilename {
		return CatalogItem{}, fmt.Errorf("%w: entry_filename %q does not match manifest entry %q", ErrCatalogItemInvalid, entryFilename, manifest.Entry)
	}

	artifactSHA := plugins.ComputeArtifactHash(rawCopy)
	if err := ValidateSHA256Hex(artifactSHA); err != nil {
		return CatalogItem{}, fmt.Errorf("%w: %v", ErrCatalogItemInvalid, err)
	}
	manifestHash, err := plugins.ComputeManifestHash(manifest)
	if err != nil {
		return CatalogItem{}, fmt.Errorf("%w: compute manifest hash: %w", ErrCatalogItemInvalid, err)
	}

	return CatalogItem{
		ID:             manifest.ID,
		Name:           manifest.Name,
		Version:        manifest.Version,
		Role:           manifest.Role,
		Summary:        strings.TrimSpace(summary),
		EntryFilename:  entryFilename,
		SourceBytes:    rawCopy,
		ArtifactSHA256: artifactSHA,
		ManifestHash:   manifestHash,
		Manifest:       cloneManifest(*manifest),
	}, nil
}

// NewCatalog builds an immutable Catalog from pre-constructed CatalogItem entries, validating
// each entry's identifiers, SHA-256 integrity, and uniqueness.
func NewCatalog(entries ...CatalogItem) (*Catalog, error) {
	items := make(map[string]CatalogItem, len(entries))
	order := make([]string, 0, len(entries))
	for _, entry := range entries {
		validated, err := validateCatalogItem(entry)
		if err != nil {
			return nil, err
		}
		if _, dup := items[validated.ID]; dup {
			return nil, fmt.Errorf("%w: duplicate plugin id %q", ErrCatalogItemInvalid, validated.ID)
		}
		items[validated.ID] = validated
		order = append(order, validated.ID)
	}
	slices.Sort(order)
	return &Catalog{
		order: order,
		items: items,
	}, nil
}

// NewCatalogFromSources parses and builds an immutable Catalog from raw embedded plugin sources
// in a single manifest-parse and SHA-256 pass.
func NewCatalogFromSources(defs ...SourceDef) (*Catalog, error) {
	items := make(map[string]CatalogItem, len(defs))
	order := make([]string, 0, len(defs))
	for _, def := range defs {
		item, err := NewCatalogItem(def.Summary, def.EntryFilename, def.SourceBytes)
		if err != nil {
			return nil, err
		}
		if _, dup := items[item.ID]; dup {
			return nil, fmt.Errorf("%w: duplicate plugin id %q", ErrCatalogItemInvalid, item.ID)
		}
		items[item.ID] = item
		order = append(order, item.ID)
	}
	slices.Sort(order)
	return &Catalog{
		order: order,
		items: items,
	}, nil
}

//go:embed github-source/github-source.ts
var embeddedGitHubSourceTS []byte

//go:embed imap-source/imap-source.ts
var embeddedIMAPSourceTS []byte

//go:embed rss-source/rss-source.ts
var embeddedRSSSourceTS []byte

//go:embed webhook-target/webhook-target.ts
var embeddedWebhookTargetTS []byte

var defaultProductionCatalog = mustBuildDefaultProductionCatalog()

func mustBuildDefaultProductionCatalog() *Catalog {
	cat, err := NewCatalogFromSources(
		SourceDef{
			Summary:       "只读同步公开 GitHub 仓库的 Issues、Pull Requests 与 Releases 状态变更（v1.2.0 基于宿主持久化实体无界跟踪、默认仅开放项、跳过草稿 PR/机器人并抑制元数据噪音，支持标签过滤与可选 PAT 提额，严格仅限公开仓库）。",
			EntryFilename: "github-source.ts",
			SourceBytes:   embeddedGitHubSourceTS,
		},
		SourceDef{
			Summary:       "只读同步公网 IMAP 邮箱（强制 Implicit TLS 与系统根证书校验，仅 EXAMINE + BODY.PEEK 零改写远端状态、零附件下载、零追踪像素纯文本提取、默认不对本地 MCP 暴露，支持多文件夹水位增量同步、三类邮件自动分类与可选线程归并）。",
			EntryFilename: "imap-source.ts",
			SourceBytes:   embeddedIMAPSourceTS,
		},
		SourceDef{
			Summary:       "只读订阅公网 RSS 2.0 与 Atom 1.0 Feed（支持多编码安全转码、线性无回溯 XML 解析、Feed 命名空间实体键、首次截断抑制基线、终批原子发布 ETag/Last-Modified 条件 GET 与可选内容更新提醒）。",
			EntryFilename: "rss-source.ts",
			SourceBytes:   embeddedRSSSourceTS,
		},
		SourceDef{
			Summary:       "将收件箱消息或历史快照外发至公网 HTTP/HTTPS Webhook 或 ntfy 端点（支持标准 JSON envelope 与 ntfy 双格式、可选 Bearer 认证与可选 HMAC-SHA256 签名、无副作用 HEAD 连接探测及严格幂等投递语义）。",
			EntryFilename: "webhook-target.ts",
			SourceBytes:   embeddedWebhookTargetTS,
		},
	)
	if err != nil {
		panic("official catalog: failed to register embedded plugins: " + err.Error())
	}
	return cat
}

// OfficialCatalog returns the default production read-only official plugin catalog.
// Catalog entries are strictly opt-in (zero preinstalled plugins on fresh startup) and
// always go through PreviewArtifact zero-execution review + SHA-256 bound user authorization.
func OfficialCatalog() *Catalog {
	return defaultProductionCatalog
}

// List returns a deterministic, sorted snapshot of all catalog items (cloned for safety).
func (c *Catalog) List() []CatalogItem {
	if c == nil || len(c.order) == 0 {
		return []CatalogItem{}
	}
	out := make([]CatalogItem, 0, len(c.order))
	for _, id := range c.order {
		if item, ok := c.items[id]; ok {
			out = append(out, item.Clone())
		}
	}
	return out
}

// Get returns a cloned CatalogItem by plugin ID.
func (c *Catalog) Get(pluginID string) (CatalogItem, bool) {
	if c == nil {
		return CatalogItem{}, false
	}
	item, ok := c.items[strings.TrimSpace(pluginID)]
	if !ok {
		return CatalogItem{}, false
	}
	return item.Clone(), true
}

// LatestSHA256 returns the current catalog SHA-256 digest for pluginID, if present.
func (c *Catalog) LatestSHA256(pluginID string) (string, bool) {
	if c == nil {
		return "", false
	}
	item, ok := c.items[strings.TrimSpace(pluginID)]
	if !ok {
		return "", false
	}
	return item.ArtifactSHA256, true
}

// Len returns the number of registered official catalog entries.
func (c *Catalog) Len() int {
	if c == nil {
		return 0
	}
	return len(c.order)
}

// ValidatePluginID enforces strict path-safe plugin identifier rules to prevent traversal.
func ValidatePluginID(id string) error {
	if id == "" || len(id) > maxCatalogIDLen {
		return fmt.Errorf("invalid plugin_id %q: must be 1..%d characters", id, maxCatalogIDLen)
	}
	if id != strings.TrimSpace(id) {
		return fmt.Errorf("invalid plugin_id %q: leading/trailing whitespace forbidden", id)
	}
	if id == "." || id == ".." || strings.Contains(id, "..") || strings.ContainsAny(id, "/\\\x00") {
		return fmt.Errorf("invalid plugin_id %q: path traversal characters forbidden", id)
	}
	if id[0] == '.' || id[len(id)-1] == '.' {
		return fmt.Errorf("invalid plugin_id %q: leading or trailing dot forbidden", id)
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		ok := (c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') ||
			c == '.' || c == '_' || c == '-'
		if !ok {
			return fmt.Errorf("invalid plugin_id %q: forbidden character %q", id, c)
		}
	}
	if filepath.Base(id) != id {
		return fmt.Errorf("invalid plugin_id %q: must be a single path segment", id)
	}
	return nil
}

// ValidateSHA256Hex validates a full lowercase 64-hex-character SHA-256 digest.
func ValidateSHA256Hex(digest string) error {
	if len(digest) != 64 {
		return fmt.Errorf("invalid sha256 %q: must be 64 lowercase hex characters", digest)
	}
	for i := 0; i < len(digest); i++ {
		c := digest[i]
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')
		if !isHex {
			return fmt.Errorf("invalid sha256 %q: must be lowercase hex", digest)
		}
	}
	return nil
}

// ValidateEntryFilename validates a single-file plugin entry filename against traversal and bad extensions.
func ValidateEntryFilename(name string) error {
	if name == "" || len(name) > maxCatalogFilenameLen {
		return fmt.Errorf("invalid entry_filename %q: must be 1..%d characters", name, maxCatalogFilenameLen)
	}
	if name != strings.TrimSpace(name) {
		return fmt.Errorf("invalid entry_filename %q: leading/trailing whitespace forbidden", name)
	}
	if name == "." || name == ".." || strings.Contains(name, "..") || strings.ContainsAny(name, "/\\\x00") {
		return fmt.Errorf("invalid entry_filename %q: path traversal characters forbidden", name)
	}
	if name[0] == '.' {
		return fmt.Errorf("invalid entry_filename %q: hidden filenames forbidden", name)
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		ok := (c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') ||
			c == '.' || c == '_' || c == '-'
		if !ok {
			return fmt.Errorf("invalid entry_filename %q: forbidden character %q", name, c)
		}
	}
	if filepath.Base(name) != name {
		return fmt.Errorf("invalid entry_filename %q: must be a single filename", name)
	}
	switch strings.ToLower(filepath.Ext(name)) {
	case ".ts", ".js", ".mts", ".mjs":
	default:
		return fmt.Errorf("invalid entry_filename %q: extension must be .ts, .js, .mts, or .mjs", name)
	}
	return nil
}

func validateCatalogItem(entry CatalogItem) (CatalogItem, error) {
	if err := ValidatePluginID(entry.ID); err != nil {
		return CatalogItem{}, fmt.Errorf("%w: %v", ErrCatalogItemInvalid, err)
	}
	if err := ValidateEntryFilename(entry.EntryFilename); err != nil {
		return CatalogItem{}, fmt.Errorf("%w: %v", ErrCatalogItemInvalid, err)
	}
	if len(entry.SourceBytes) == 0 {
		return CatalogItem{}, fmt.Errorf("%w: source bytes must not be empty for %q", ErrCatalogItemInvalid, entry.ID)
	}
	parsedManifest, err := plugins.ParseEmbeddedManifest(entry.SourceBytes)
	if err != nil {
		return CatalogItem{}, fmt.Errorf("%w: embedded manifest for %q invalid: %w", ErrCatalogItemInvalid, entry.ID, err)
	}
	if parsedManifest.ID != entry.ID {
		return CatalogItem{}, fmt.Errorf("%w: catalog id %q does not match manifest id %q", ErrCatalogItemInvalid, entry.ID, parsedManifest.ID)
	}
	if parsedManifest.Entry != "" && parsedManifest.Entry != entry.EntryFilename {
		return CatalogItem{}, fmt.Errorf("%w: entry_filename %q does not match manifest entry %q", ErrCatalogItemInvalid, entry.EntryFilename, parsedManifest.Entry)
	}
	if entry.Role != "" && entry.Role != parsedManifest.Role {
		return CatalogItem{}, fmt.Errorf("%w: catalog role %q does not match manifest role %q", ErrCatalogItemInvalid, entry.Role, parsedManifest.Role)
	}
	name := strings.TrimSpace(entry.Name)
	if name != "" && name != parsedManifest.Name {
		return CatalogItem{}, fmt.Errorf("%w: catalog name %q does not match manifest name %q", ErrCatalogItemInvalid, name, parsedManifest.Name)
	}
	if name == "" {
		name = parsedManifest.Name
	}
	version := strings.TrimSpace(entry.Version)
	if version != "" && version != parsedManifest.Version {
		return CatalogItem{}, fmt.Errorf("%w: catalog version %q does not match manifest version %q", ErrCatalogItemInvalid, version, parsedManifest.Version)
	}
	if version == "" {
		version = parsedManifest.Version
	}

	actualSHA := plugins.ComputeArtifactHash(entry.SourceBytes)
	if entry.ArtifactSHA256 != "" && !strings.EqualFold(entry.ArtifactSHA256, actualSHA) {
		return CatalogItem{}, fmt.Errorf("%w: sha256 mismatch for %q: declared %s, actual %s", ErrCatalogItemInvalid, entry.ID, entry.ArtifactSHA256, actualSHA)
	}
	if err := ValidateSHA256Hex(actualSHA); err != nil {
		return CatalogItem{}, fmt.Errorf("%w: %v", ErrCatalogItemInvalid, err)
	}
	actualManifestHash, err := plugins.ComputeManifestHash(parsedManifest)
	if err != nil {
		return CatalogItem{}, fmt.Errorf("%w: compute manifest hash for %q: %w", ErrCatalogItemInvalid, entry.ID, err)
	}
	if entry.ManifestHash != "" && !strings.EqualFold(entry.ManifestHash, actualManifestHash) {
		return CatalogItem{}, fmt.Errorf("%w: manifest hash mismatch for %q", ErrCatalogItemInvalid, entry.ID)
	}

	return CatalogItem{
		ID:             parsedManifest.ID,
		Name:           name,
		Version:        version,
		Role:           parsedManifest.Role,
		Summary:        strings.TrimSpace(entry.Summary),
		EntryFilename:  entry.EntryFilename,
		SourceBytes:    append([]byte(nil), entry.SourceBytes...),
		ArtifactSHA256: actualSHA,
		ManifestHash:   actualManifestHash,
		Manifest:       cloneManifest(*parsedManifest),
	}, nil
}

func cloneManifest(m plugins.Manifest) plugins.Manifest {
	cp := m
	cp.Exports = slices.Clone(m.Exports)
	cp.KindLabels = maps.Clone(m.KindLabels)
	if len(m.ConfigSchema) > 0 {
		cp.ConfigSchema = append([]byte(nil), m.ConfigSchema...)
	}
	cp.Permissions.Network.Hosts = slices.Clone(m.Permissions.Network.Hosts)
	cp.Permissions.Network.DeriveHostsFromConfig = slices.Clone(m.Permissions.Network.DeriveHostsFromConfig)
	cp.Permissions.Secrets = slices.Clone(m.Permissions.Secrets)
	cp.Permissions.OptionalSecrets = slices.Clone(m.Permissions.OptionalSecrets)
	cp.Permissions.CryptoHMACSecrets = slices.Clone(m.Permissions.CryptoHMACSecrets)
	if m.Permissions.IMAP != nil {
		imapCopy := *m.Permissions.IMAP
		cp.Permissions.IMAP = &imapCopy
	}
	if len(m.Permissions.AuthBindings) > 0 {
		cp.Permissions.AuthBindings = make([]plugins.AuthBinding, len(m.Permissions.AuthBindings))
		for i, b := range m.Permissions.AuthBindings {
			nb := b
			nb.RepoStreams = slices.Clone(b.RepoStreams)
			nb.Methods = slices.Clone(b.Methods)
			nb.ExactPaths = slices.Clone(b.ExactPaths)
			nb.PathPrefixes = slices.Clone(b.PathPrefixes)
			nb.AllowedQueryParams = slices.Clone(b.AllowedQueryParams)
			cp.Permissions.AuthBindings[i] = nb
		}
	}
	return cp
}
