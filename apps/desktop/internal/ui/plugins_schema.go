package ui

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/LoTwT/postperch/apps/desktop/internal/plugins"
)

type configFieldType string

const (
	configFieldString      configFieldType = "string"
	configFieldInteger     configFieldType = "integer"
	configFieldNumber      configFieldType = "number"
	configFieldBoolean     configFieldType = "boolean"
	configFieldEnum        configFieldType = "enum"
	configFieldStringArray configFieldType = "string_array"
	configFieldJSON        configFieldType = "json"
)

// configFieldSpec is dynamically derived exclusively from a plugin Manifest's JSON config_schema.
// Zero business-specific plugin fields (RSS, GitHub, Webhook, etc.) are hardcoded anywhere in UI.
type configFieldSpec struct {
	Key         string
	Label       string
	Description string
	Type        configFieldType
	Format      string
	Required    bool
	Enum        []string
	Default     any
	DerivesHost bool
}

type jsonSchemaDoc struct {
	Type       string                       `json:"type"`
	Required   []string                     `json:"required"`
	Properties map[string]jsonSchemaPropDoc `json:"properties"`
}

type jsonSchemaPropDoc struct {
	Type        string            `json:"type"`
	Title       string            `json:"title"`
	Description string            `json:"description"`
	Format      string            `json:"format"`
	Enum        []json.RawMessage `json:"enum"`
	Default     any               `json:"default"`
	Items       *struct {
		Type string `json:"type"`
	} `json:"items"`
}

func parseConfigSchema(raw json.RawMessage, deriveKeys []string) []configFieldSpec {
	if len(raw) == 0 {
		return nil
	}
	var doc jsonSchemaDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil
	}
	if len(doc.Properties) == 0 {
		return nil
	}
	reqSet := make(map[string]struct{}, len(doc.Required))
	for _, r := range doc.Required {
		reqSet[r] = struct{}{}
	}
	deriveSet := make(map[string]struct{}, len(deriveKeys))
	for _, k := range deriveKeys {
		deriveSet[k] = struct{}{}
	}

	specs := make([]configFieldSpec, 0, len(doc.Properties))
	for key, prop := range doc.Properties {
		_, req := reqSet[key]
		_, derives := deriveSet[key]
		label := strings.TrimSpace(prop.Title)
		if label == "" {
			label = key
		}
		ft := resolveConfigFieldType(prop)
		var enumOpts []string
		if len(prop.Enum) > 0 {
			for _, rawOpt := range prop.Enum {
				var sOpt string
				if err := json.Unmarshal(rawOpt, &sOpt); err == nil {
					enumOpts = append(enumOpts, sOpt)
				} else {
					enumOpts = append(enumOpts, strings.TrimSpace(string(rawOpt)))
				}
			}
			if len(enumOpts) > 0 && ft != configFieldBoolean {
				ft = configFieldEnum
			}
		}
		specs = append(specs, configFieldSpec{
			Key:         key,
			Label:       label,
			Description: strings.TrimSpace(prop.Description),
			Type:        ft,
			Format:      strings.ToLower(strings.TrimSpace(prop.Format)),
			Required:    req,
			Enum:        enumOpts,
			Default:     prop.Default,
			DerivesHost: derives,
		})
	}

	sort.Slice(specs, func(i, j int) bool {
		if specs[i].Required != specs[j].Required {
			return specs[i].Required
		}
		return specs[i].Key < specs[j].Key
	})
	return specs
}

func resolveConfigFieldType(prop jsonSchemaPropDoc) configFieldType {
	switch strings.ToLower(strings.TrimSpace(prop.Type)) {
	case "string":
		return configFieldString
	case "integer":
		return configFieldInteger
	case "number":
		return configFieldNumber
	case "boolean":
		return configFieldBoolean
	case "array":
		if prop.Items == nil || strings.EqualFold(strings.TrimSpace(prop.Items.Type), "string") {
			return configFieldStringArray
		}
		return configFieldJSON
	case "":
		return configFieldString
	default:
		return configFieldJSON
	}
}

func configValuesToDraft(specs []configFieldSpec, cfg map[string]any) (map[string]string, map[string]bool) {
	strVals := make(map[string]string, len(specs))
	boolVals := make(map[string]bool, len(specs))

	for _, sp := range specs {
		val, exists := cfg[sp.Key]
		if !exists || val == nil {
			val = sp.Default
		}
		switch sp.Type {
		case configFieldBoolean:
			if b, ok := val.(bool); ok {
				boolVals[sp.Key] = b
			} else {
				boolVals[sp.Key] = false
			}
		case configFieldEnum:
			if val != nil {
				strVals[sp.Key] = fmt.Sprint(val)
			} else if len(sp.Enum) > 0 {
				strVals[sp.Key] = sp.Enum[0]
			} else {
				strVals[sp.Key] = ""
			}
		case configFieldStringArray:
			strVals[sp.Key] = formatStringArrayDraft(val)
		case configFieldInteger:
			switch n := val.(type) {
			case float64:
				strVals[sp.Key] = strconv.FormatInt(int64(n), 10)
			case int64:
				strVals[sp.Key] = strconv.FormatInt(n, 10)
			case int:
				strVals[sp.Key] = strconv.Itoa(n)
			case json.Number:
				strVals[sp.Key] = n.String()
			case string:
				strVals[sp.Key] = n
			default:
				if val != nil {
					strVals[sp.Key] = fmt.Sprint(val)
				} else {
					strVals[sp.Key] = ""
				}
			}
		case configFieldNumber:
			if val != nil {
				strVals[sp.Key] = fmt.Sprint(val)
			} else {
				strVals[sp.Key] = ""
			}
		case configFieldJSON:
			if val != nil {
				if b, err := json.Marshal(val); err == nil {
					strVals[sp.Key] = string(b)
				}
			} else {
				strVals[sp.Key] = ""
			}
		default:
			if sVal, ok := val.(string); ok {
				strVals[sp.Key] = sVal
			} else if val != nil {
				strVals[sp.Key] = fmt.Sprint(val)
			} else {
				strVals[sp.Key] = ""
			}
		}
	}
	return strVals, boolVals
}

func formatStringArrayDraft(val any) string {
	switch arr := val.(type) {
	case []string:
		return strings.Join(arr, "\n")
	case []any:
		lines := make([]string, 0, len(arr))
		for _, item := range arr {
			if item == nil {
				continue
			}
			lines = append(lines, fmt.Sprint(item))
		}
		return strings.Join(lines, "\n")
	case string:
		return arr
	default:
		return ""
	}
}

func parseDraftToConfigMap(
	specs []configFieldSpec,
	strVals map[string]string,
	boolVals map[string]bool,
	base map[string]any,
) (map[string]any, error) {
	out := make(map[string]any, len(base)+len(specs))
	maps.Copy(out, base)

	for _, sp := range specs {
		switch sp.Type {
		case configFieldBoolean:
			out[sp.Key] = boolVals[sp.Key]
		case configFieldEnum:
			v := strVals[sp.Key]
			if v == "" {
				if sp.Required {
					return nil, fmt.Errorf("请为「%s」选择有效值", sp.Label)
				}
				delete(out, sp.Key)
				continue
			}
			if len(sp.Enum) > 0 && !slices.Contains(sp.Enum, v) {
				return nil, fmt.Errorf("「%s」的取值不在允许枚举范围内", sp.Label)
			}
			out[sp.Key] = v
		case configFieldInteger:
			raw := strings.TrimSpace(strVals[sp.Key])
			if raw == "" {
				if sp.Required {
					return nil, fmt.Errorf("请填写必填整数项「%s」", sp.Label)
				}
				delete(out, sp.Key)
				continue
			}
			n, err := strconv.ParseInt(raw, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("「%s」必须为合法整数", sp.Label)
			}
			out[sp.Key] = n
		case configFieldNumber:
			raw := strings.TrimSpace(strVals[sp.Key])
			if raw == "" {
				if sp.Required {
					return nil, fmt.Errorf("请填写必填数值项「%s」", sp.Label)
				}
				delete(out, sp.Key)
				continue
			}
			f, err := strconv.ParseFloat(raw, 64)
			if err != nil {
				return nil, fmt.Errorf("「%s」必须为合法数字", sp.Label)
			}
			out[sp.Key] = f
		case configFieldStringArray:
			raw := strVals[sp.Key]
			lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
			items := make([]string, 0, len(lines))
			for _, line := range lines {
				if line == "" {
					continue
				}
				if sp.DerivesHost || sp.Format == "uri" || sp.Format == "url" {
					if err := validateConfigURLValue(sp.Label, line); err != nil {
						return nil, err
					}
				}
				items = append(items, line)
			}
			if len(items) == 0 {
				if sp.Required {
					return nil, fmt.Errorf("请至少填写一项「%s」", sp.Label)
				}
				delete(out, sp.Key)
				continue
			}
			out[sp.Key] = items
		case configFieldJSON:
			raw := strings.TrimSpace(strVals[sp.Key])
			if raw == "" {
				if sp.Required {
					return nil, fmt.Errorf("请填写必填项「%s」", sp.Label)
				}
				delete(out, sp.Key)
				continue
			}
			var parsed any
			if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
				return nil, fmt.Errorf("「%s」不是合法 JSON 格式", sp.Label)
			}
			out[sp.Key] = parsed
		default:
			v := strVals[sp.Key]
			if v == "" {
				if sp.Required {
					return nil, fmt.Errorf("请填写必填项「%s」", sp.Label)
				}
				delete(out, sp.Key)
				continue
			}
			if sp.DerivesHost || sp.Format == "uri" || sp.Format == "url" {
				if err := validateConfigURLValue(sp.Label, v); err != nil {
					return nil, err
				}
			}
			out[sp.Key] = v
		}
	}
	return out, nil
}

func validateConfigURLValue(label, raw string) error {
	if raw != strings.TrimSpace(raw) {
		return fmt.Errorf("「%s」地址首尾不能包含空白字符", label)
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return fmt.Errorf("「%s」必须为完整的 http:// 或 https:// 地址", label)
	}
	return nil
}

type derivedTargetsDiff struct {
	NewHosts         []string
	NewLoopbackAddrs []string
	NewAuthEndpoints []string
	NeedsApproval    bool
}

// computeDerivedTargetsDiff inspects whether nextCfg derives any host, exact loopback ip:port,
// or config-derived auth binding endpoint not already present in currentApproval.
func computeDerivedTargetsDiff(
	manifest *plugins.Manifest,
	currentApproval *plugins.ApprovalRecord,
	nextCfg map[string]any,
) (derivedTargetsDiff, error) {
	if manifest == nil || currentApproval == nil {
		return derivedTargetsDiff{}, nil
	}
	hosts, loopbacks, err := plugins.DeriveNetworkTargetsFromConfig(manifest, nextCfg)
	if err != nil {
		return derivedTargetsDiff{}, err
	}
	_, derivedBindings, err := plugins.ResolveAuthBindings(manifest, nextCfg)
	if err != nil {
		return derivedTargetsDiff{}, err
	}

	approvedHosts := make(map[string]struct{}, len(currentApproval.ApprovedHosts))
	for _, h := range currentApproval.ApprovedHosts {
		approvedHosts[strings.ToLower(strings.TrimSpace(h))] = struct{}{}
	}
	approvedLoops := make(map[string]struct{}, len(currentApproval.ApprovedLoopbackAddrs))
	for _, a := range currentApproval.ApprovedLoopbackAddrs {
		approvedLoops[strings.ToLower(strings.TrimSpace(a))] = struct{}{}
	}
	approvedAuthKeys := make(map[string]struct{}, len(currentApproval.ApprovedDerivedAuthBinding))
	for _, b := range currentApproval.ApprovedDerivedAuthBinding {
		approvedAuthKeys[canonicalAuthBindingKey(b)] = struct{}{}
	}

	var diff derivedTargetsDiff
	for _, h := range hosts {
		if _, ok := approvedHosts[strings.ToLower(strings.TrimSpace(h))]; !ok {
			diff.NewHosts = append(diff.NewHosts, h)
		}
	}
	for _, a := range loopbacks {
		if _, ok := approvedLoops[strings.ToLower(strings.TrimSpace(a))]; !ok {
			diff.NewLoopbackAddrs = append(diff.NewLoopbackAddrs, a)
		}
	}
	for _, b := range derivedBindings {
		if _, ok := approvedAuthKeys[canonicalAuthBindingKey(b)]; !ok {
			pathPart := "/"
			if len(b.ExactPaths) > 0 {
				pathPart = b.ExactPaths[0]
			}
			diff.NewAuthEndpoints = append(diff.NewAuthEndpoints, fmt.Sprintf("%s://%s:%s%s", b.Scheme, b.Host, b.Port, pathPart))
		}
	}
	slices.Sort(diff.NewHosts)
	slices.Sort(diff.NewLoopbackAddrs)
	slices.Sort(diff.NewAuthEndpoints)
	diff.NeedsApproval = len(diff.NewHosts) > 0 || len(diff.NewLoopbackAddrs) > 0 || len(diff.NewAuthEndpoints) > 0
	return diff, nil
}

// Fingerprint produces a collision-free canonical key for the exact set of newly derived
// hosts, loopback ip:port targets, and derived auth endpoints so approval checkboxes stay
// strictly bound to the reviewed snapshot (R3).
func (d derivedTargetsDiff) Fingerprint() string {
	if !d.NeedsApproval {
		return ""
	}
	writeList := func(b *strings.Builder, tag string, items []string) {
		sorted := slices.Clone(items)
		slices.Sort(sorted)
		fmt.Fprintf(b, "%s:%d[", tag, len(sorted))
		for _, item := range sorted {
			fmt.Fprintf(b, "%d:%s;", len(item), item)
		}
		b.WriteByte(']')
	}
	var b strings.Builder
	writeList(&b, "h", d.NewHosts)
	writeList(&b, "l", d.NewLoopbackAddrs)
	writeList(&b, "a", d.NewAuthEndpoints)
	return b.String()
}

func normalizeBindingForDisplay(b plugins.AuthBinding) plugins.AuthBinding {
	out := b
	out.SecretRef = strings.TrimSpace(out.SecretRef)
	out.FromConfigKey = strings.TrimSpace(out.FromConfigKey)
	out.Scheme = strings.ToLower(strings.TrimSpace(out.Scheme))
	out.Host = strings.ToLower(strings.TrimSpace(out.Host))
	out.Port = strings.TrimSpace(out.Port)
	if out.FromConfigKey == "" && out.Port == "" {
		switch out.Scheme {
		case "http":
			out.Port = "80"
		case "https":
			out.Port = "443"
		}
	}
	methods := make([]string, 0, len(out.Methods))
	for _, m := range out.Methods {
		m = strings.ToUpper(strings.TrimSpace(m))
		if m != "" && !slices.Contains(methods, m) {
			methods = append(methods, m)
		}
	}
	slices.Sort(methods)
	out.Methods = methods

	exactPaths := slices.Clone(out.ExactPaths)
	slices.Sort(exactPaths)
	out.ExactPaths = exactPaths

	prefixes := make([]string, 0, len(out.PathPrefixes)+1)
	if out.PathPrefix != "" {
		prefixes = append(prefixes, out.PathPrefix)
	}
	for _, p := range out.PathPrefixes {
		if p != "" && !slices.Contains(prefixes, p) {
			prefixes = append(prefixes, p)
		}
	}
	slices.Sort(prefixes)
	out.PathPrefix = ""
	out.PathPrefixes = prefixes

	allowedQuery := make([]string, 0, len(out.AllowedQueryParams))
	for _, q := range out.AllowedQueryParams {
		q = strings.TrimSpace(q)
		if q != "" && !slices.Contains(allowedQuery, q) {
			allowedQuery = append(allowedQuery, q)
		}
	}
	slices.Sort(allowedQuery)
	out.AllowedQueryParams = allowedQuery

	out.HeaderName = strings.TrimSpace(out.HeaderName)
	out.HeaderTemplate = strings.TrimSpace(out.HeaderTemplate)
	return out
}

// canonicalAuthBindingKey encodes EVERY field of a normalized 5-tuple AuthBinding
// (secret, target/from_config_key, scheme, host, port, methods, exact_paths, disallow_query_on_exact,
// path_prefixes, allowed_query_params, header_name, header_template) without ambiguity (R2).
func canonicalAuthBindingKey(b plugins.AuthBinding) string {
	n := normalizeBindingForDisplay(b)
	raw, err := json.Marshal(n)
	if err != nil {
		return fmt.Sprintf("%+v", n)
	}
	return string(raw)
}

// formatAuthBindingDetail renders every component of a normalized 5-tuple AuthBinding
// for explicit user review in the Static Manifest Permission Review and Reauthorize modals (R2).
func formatAuthBindingDetail(b plugins.AuthBinding) string {
	n := normalizeBindingForDisplay(b)
	var target string
	if n.FromConfigKey != "" {
		target = fmt.Sprintf("配置派生(%s)", n.FromConfigKey)
	} else {
		target = fmt.Sprintf("%s://%s:%s", n.Scheme, n.Host, n.Port)
	}

	var pathParts []string
	if len(n.ExactPaths) > 0 {
		pDesc := "精确路径=" + strings.Join(n.ExactPaths, ", ")
		if n.DisallowQueryExact {
			pDesc += "（禁止查询参数）"
		}
		pathParts = append(pathParts, pDesc)
	}
	if len(n.PathPrefixes) > 0 {
		pathParts = append(pathParts, "路径前缀="+strings.Join(n.PathPrefixes, ", "))
	}
	if len(pathParts) == 0 && n.FromConfigKey != "" {
		pathParts = append(pathParts, "精确路径=由配置地址派生")
	}

	var queryParts []string
	if len(n.AllowedQueryParams) > 0 {
		queryParts = append(queryParts, "允许查询参数="+strings.Join(n.AllowedQueryParams, ", "))
	}
	if n.DisallowQueryExact && len(n.ExactPaths) == 0 {
		queryParts = append(queryParts, "精确路径禁止查询参数")
	}

	parts := []string{
		fmt.Sprintf("凭据=%s", n.SecretRef),
		fmt.Sprintf("目标=%s", target),
		fmt.Sprintf("方法=%s", strings.Join(n.Methods, "/")),
	}
	parts = append(parts, pathParts...)
	parts = append(parts, queryParts...)
	parts = append(parts, fmt.Sprintf("请求头=%s: %s", n.HeaderName, n.HeaderTemplate))
	return strings.Join(parts, " · ")
}

func decodePluginManifest(raw json.RawMessage) *plugins.Manifest {
	if len(raw) == 0 {
		return nil
	}
	var m plugins.Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil
	}
	return &m
}

func decodeApprovalRecord(raw json.RawMessage) *plugins.ApprovalRecord {
	if len(raw) == 0 {
		return nil
	}
	var a plugins.ApprovalRecord
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil
	}
	return &a
}

func decodePluginConfigMap(raw json.RawMessage) map[string]any {
	if len(raw) == 0 {
		return map[string]any{}
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return map[string]any{}
	}
	return m
}

func shortDigest(hexStr string) string {
	s := strings.TrimSpace(hexStr)
	if len(s) <= 16 {
		return s
	}
	return s[:12] + "…" + s[len(s)-6:]
}

// sanitizeUserVisibleSummary strips internal protocol URIs and raw field names from
// runtime diagnostic strings before rendering them in user-facing UI surfaces.
func sanitizeUserVisibleSummary(raw string) string {
	if raw == "" {
		return ""
	}
	replacer := strings.NewReplacer(
		"postperch://events", "事件流",
		"postperch://inbox", "收件箱事件流",
		"postperch://", "内部资源/",
		"request_id", "外发请求编号",
		"delivery_id", "交付编号",
	)
	return replacer.Replace(raw)
}
