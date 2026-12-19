package ui

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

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
	EnumLabels  map[string]string
	EnumAliases map[string]string
	InvalidEnum bool
	Default     any
	Minimum     *float64
	Maximum     *float64
	MinItems    *int
	MaxItems    *int
	Order       *int
	DerivesHost bool
	DerivesAuth bool
	DerivesIMAP bool
}

func (sp configFieldSpec) EnumOptionLabel(val string) string {
	val = sp.NormalizeEnumValue(val)
	if len(sp.EnumLabels) > 0 {
		if lbl := strings.TrimSpace(sp.EnumLabels[val]); lbl != "" {
			return lbl
		}
	}
	if val == "" {
		return "（空值）"
	}
	return val
}

// NormalizeEnumValue maps a declared x-enum-aliases value to its canonical enum option
// when the target exists in sp.Enum; canonical options and unknown values pass through unchanged.
func (sp configFieldSpec) NormalizeEnumValue(val string) string {
	if slices.Contains(sp.Enum, val) {
		return val
	}
	if len(sp.EnumAliases) > 0 {
		if canonical, ok := sp.EnumAliases[val]; ok && slices.Contains(sp.Enum, canonical) {
			return canonical
		}
	}
	return val
}

type jsonSchemaDoc struct {
	Type       string                       `json:"type"`
	Required   []string                     `json:"required"`
	Properties map[string]jsonSchemaPropDoc `json:"properties"`
}

type jsonSchemaPropDoc struct {
	Type        string          `json:"type"`
	Title       string          `json:"title"`
	Description string          `json:"description"`
	Format      string          `json:"format"`
	Enum        json.RawMessage `json:"enum"`
	EnumLabels  json.RawMessage `json:"x-enum-labels"`
	EnumAliases json.RawMessage `json:"x-enum-aliases"`
	Default     any             `json:"default"`
	Minimum     *float64        `json:"minimum"`
	Maximum     *float64        `json:"maximum"`
	MinItems    *int            `json:"minItems"`
	MaxItems    *int            `json:"maxItems"`
	Order       json.RawMessage `json:"x-order"`
	Items       *struct {
		Type string `json:"type"`
	} `json:"items"`
}

func collectAuthDerivedConfigKeys(m *plugins.Manifest) []string {
	if m == nil || len(m.Permissions.AuthBindings) == 0 {
		return nil
	}
	var keys []string
	for _, b := range m.Permissions.AuthBindings {
		if k := strings.TrimSpace(b.FromConfigKey); k != "" && !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
		if k := strings.TrimSpace(b.RepoConfigKey); k != "" && !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
	}
	return keys
}

func collectIMAPDerivedConfigKeys(m *plugins.Manifest) []string {
	if m == nil || m.Permissions.IMAP == nil {
		return nil
	}
	var keys []string
	if k := strings.TrimSpace(m.Permissions.IMAP.FromConfigHostKey); k != "" {
		keys = append(keys, k)
	}
	if k := strings.TrimSpace(m.Permissions.IMAP.FromConfigPortKey); k != "" && !slices.Contains(keys, k) {
		keys = append(keys, k)
	}
	return keys
}

func parseConfigSchemaForManifest(m *plugins.Manifest) []configFieldSpec {
	if m == nil {
		return nil
	}
	return parseConfigSchemaWithDerivedKeys(
		m.ConfigSchema,
		m.Permissions.Network.DeriveHostsFromConfig,
		collectAuthDerivedConfigKeys(m),
		collectIMAPDerivedConfigKeys(m),
	)
}

func parseConfigSchema(raw json.RawMessage, deriveKeys []string) []configFieldSpec {
	return parseConfigSchemaWithDerivedKeys(raw, deriveKeys, nil, nil)
}

func parseConfigSchemaWithAuthKeys(raw json.RawMessage, deriveKeys []string, authDeriveKeys []string) []configFieldSpec {
	return parseConfigSchemaWithDerivedKeys(raw, deriveKeys, authDeriveKeys, nil)
}

func parseConfigSchemaWithDerivedKeys(raw json.RawMessage, deriveKeys []string, authDeriveKeys []string, imapDeriveKeys []string) []configFieldSpec {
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
	authDeriveSet := make(map[string]struct{}, len(authDeriveKeys))
	for _, k := range authDeriveKeys {
		authDeriveSet[k] = struct{}{}
	}
	imapDeriveSet := make(map[string]struct{}, len(imapDeriveKeys))
	for _, k := range imapDeriveKeys {
		imapDeriveSet[k] = struct{}{}
	}

	specs := make([]configFieldSpec, 0, len(doc.Properties))
	for key, prop := range doc.Properties {
		_, req := reqSet[key]
		_, derives := deriveSet[key]
		_, derivesAuth := authDeriveSet[key]
		_, derivesIMAP := imapDeriveSet[key]
		label := strings.TrimSpace(prop.Title)
		if label == "" {
			label = key
		}
		ft := resolveConfigFieldType(prop)
		enumDeclared, enumOpts := parseSchemaEnum(prop.Enum, ft)
		invalidEnum := false
		if enumDeclared && ft != configFieldBoolean {
			if ft == configFieldString {
				ft = configFieldEnum
				invalidEnum = len(enumOpts) == 0
			} else if len(enumOpts) > 0 {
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
			EnumLabels:  parseSchemaEnumLabels(prop.EnumLabels),
			EnumAliases: parseSchemaEnumAliases(prop.EnumAliases, enumOpts),
			InvalidEnum: invalidEnum,
			Default:     prop.Default,
			Minimum:     cloneFloat64Ptr(prop.Minimum),
			Maximum:     cloneFloat64Ptr(prop.Maximum),
			MinItems:    cloneIntPtr(prop.MinItems),
			MaxItems:    cloneIntPtr(prop.MaxItems),
			Order:       parseSchemaOrder(prop.Order),
			DerivesHost: derives,
			DerivesAuth: derivesAuth,
			DerivesIMAP: derivesIMAP,
		})
	}

	sort.Slice(specs, func(i, j int) bool {
		hasOrderI := specs[i].Order != nil
		hasOrderJ := specs[j].Order != nil
		if hasOrderI != hasOrderJ {
			return hasOrderI
		}
		if hasOrderI && *specs[i].Order != *specs[j].Order {
			return *specs[i].Order < *specs[j].Order
		}
		if specs[i].Required != specs[j].Required {
			return specs[i].Required
		}
		return specs[i].Key < specs[j].Key
	})
	return specs
}

func cloneFloat64Ptr(v *float64) *float64 {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}

func cloneIntPtr(v *int) *int {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}

func parseSchemaEnum(raw json.RawMessage, ft configFieldType) (declared bool, opts []string) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" || !strings.HasPrefix(trimmed, "[") {
		return false, nil
	}
	var rawItems []json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &rawItems); err != nil {
		return false, nil
	}
	for _, rawOpt := range rawItems {
		optTrim := strings.TrimSpace(string(rawOpt))
		if optTrim == "" || optTrim == "null" {
			continue
		}
		if ft == configFieldString {
			// Strictly accept only JSON string tokens (starting with '"'); discard null/number/bool/object/array
			// while preserving explicitly declared empty string "".
			if !strings.HasPrefix(optTrim, "\"") {
				continue
			}
			var sOpt string
			if err := json.Unmarshal([]byte(optTrim), &sOpt); err == nil && !slices.Contains(opts, sOpt) {
				opts = append(opts, sOpt)
			}
			continue
		}
		if strings.HasPrefix(optTrim, "\"") {
			var sOpt string
			if err := json.Unmarshal([]byte(optTrim), &sOpt); err == nil && !slices.Contains(opts, sOpt) {
				opts = append(opts, sOpt)
			}
			continue
		}
		if !slices.Contains(opts, optTrim) {
			opts = append(opts, optTrim)
		}
	}
	return true, opts
}

func parseSchemaOrder(raw json.RawMessage) *int {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	var order int
	if err := json.Unmarshal([]byte(trimmed), &order); err != nil {
		return nil
	}
	return &order
}

func parseSchemaEnumLabels(raw json.RawMessage) map[string]string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &rawMap); err != nil || len(rawMap) == 0 {
		return nil
	}
	labels := make(map[string]string, len(rawMap))
	for k, v := range rawMap {
		var sVal string
		if err := json.Unmarshal(v, &sVal); err != nil {
			continue
		}
		if clean := strings.TrimSpace(sVal); clean != "" {
			labels[k] = clean
		}
	}
	if len(labels) == 0 {
		return nil
	}
	return labels
}

func parseSchemaEnumAliases(raw json.RawMessage, validEnum []string) map[string]string {
	if len(validEnum) == 0 {
		return nil
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &rawMap); err != nil || len(rawMap) == 0 {
		return nil
	}
	enumSet := make(map[string]struct{}, len(validEnum))
	for _, opt := range validEnum {
		enumSet[opt] = struct{}{}
	}
	aliases := make(map[string]string, len(rawMap))
	for alias, v := range rawMap {
		if _, isCanonical := enumSet[alias]; isCanonical {
			continue
		}
		trimmedVal := strings.TrimSpace(string(v))
		if len(trimmedVal) == 0 || trimmedVal[0] != '"' {
			continue
		}
		var target string
		if err := json.Unmarshal([]byte(trimmedVal), &target); err != nil {
			continue
		}
		if _, ok := enumSet[target]; !ok {
			continue
		}
		aliases[alias] = target
	}
	if len(aliases) == 0 {
		return nil
	}
	return aliases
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
			if sp.InvalidEnum || len(sp.Enum) == 0 {
				strVals[sp.Key] = ""
			} else if val != nil {
				sVal := sp.NormalizeEnumValue(fmt.Sprint(val))
				if sVal == "" && !slices.Contains(sp.Enum, "") {
					if defVal, ok := schemaEnumDefaultValue(sp); ok {
						sVal = defVal
					} else {
						sVal = sp.Enum[0]
					}
				}
				strVals[sp.Key] = sVal
			} else if defVal, ok := schemaEnumDefaultValue(sp); ok {
				strVals[sp.Key] = defVal
			} else {
				strVals[sp.Key] = sp.Enum[0]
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
			if sp.InvalidEnum || len(sp.Enum) == 0 {
				return nil, fmt.Errorf("「%s」的枚举配置无效（缺少可用字符串选项）", sp.Label)
			}
			v, hasDraft := strVals[sp.Key]
			if hasDraft {
				v = sp.NormalizeEnumValue(v)
			}
			hasEmptyOption := slices.Contains(sp.Enum, "")
			if !hasDraft || (v == "" && !hasEmptyOption) {
				if defVal, ok := schemaEnumDefaultValue(sp); ok {
					v = defVal
				} else if !hasEmptyOption {
					if sp.Required {
						return nil, fmt.Errorf("请为「%s」选择有效值", sp.Label)
					}
					delete(out, sp.Key)
					continue
				}
			}
			v = sp.NormalizeEnumValue(v)
			if !slices.Contains(sp.Enum, v) {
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
			if sp.Minimum != nil && float64(n) < *sp.Minimum {
				return nil, fmt.Errorf("「%s」不能小于 %s", sp.Label, formatSchemaBound(*sp.Minimum))
			}
			if sp.Maximum != nil && float64(n) > *sp.Maximum {
				return nil, fmt.Errorf("「%s」不能大于 %s", sp.Label, formatSchemaBound(*sp.Maximum))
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
			if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
				return nil, fmt.Errorf("「%s」必须为合法数字", sp.Label)
			}
			if sp.Minimum != nil && f < *sp.Minimum {
				return nil, fmt.Errorf("「%s」不能小于 %s", sp.Label, formatSchemaBound(*sp.Minimum))
			}
			if sp.Maximum != nil && f > *sp.Maximum {
				return nil, fmt.Errorf("「%s」不能大于 %s", sp.Label, formatSchemaBound(*sp.Maximum))
			}
			out[sp.Key] = f
		case configFieldStringArray:
			raw := strVals[sp.Key]
			lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
			items := make([]string, 0, len(lines))
			for _, line := range lines {
				trimmed := strings.TrimSpace(line)
				if trimmed == "" {
					continue
				}
				if sp.DerivesHost || sp.Format == "uri" || sp.Format == "url" {
					if err := validateConfigURLValue(sp.Label, trimmed); err != nil {
						return nil, err
					}
				}
				items = append(items, trimmed)
			}
			if len(items) == 0 {
				if !sp.Required {
					delete(out, sp.Key)
					continue
				}
				if sp.MinItems != nil && *sp.MinItems > 0 {
					return nil, fmt.Errorf("「%s」至少需要填写 %d 项", sp.Label, *sp.MinItems)
				}
				return nil, fmt.Errorf("请至少填写一项「%s」", sp.Label)
			}
			if sp.MinItems != nil && len(items) < *sp.MinItems {
				return nil, fmt.Errorf("「%s」至少需要填写 %d 项", sp.Label, *sp.MinItems)
			}
			if sp.MaxItems != nil && len(items) > *sp.MaxItems {
				return nil, fmt.Errorf("「%s」最多允许填写 %d 项", sp.Label, *sp.MaxItems)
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

func formatSchemaBound(v float64) string {
	if v == math.Trunc(v) {
		return strconv.FormatInt(int64(v), 10)
	}
	return strconv.FormatFloat(v, 'f', -1, 64)
}

func schemaEnumDefaultValue(sp configFieldSpec) (string, bool) {
	if sp.InvalidEnum || len(sp.Enum) == 0 || sp.Default == nil {
		return "", false
	}
	defStr, ok := sp.Default.(string)
	if !ok {
		return "", false
	}
	defStr = sp.NormalizeEnumValue(defStr)
	if !slices.Contains(sp.Enum, defStr) {
		return "", false
	}
	return defStr, true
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

// buildDraftConfigForDerivedPreview extracts draft values needed for live derived-target
// preview in the install review modal even while unrelated required fields are still empty.
func buildDraftConfigForDerivedPreview(
	specs []configFieldSpec,
	strVals map[string]string,
	boolVals map[string]bool,
) map[string]any {
	out := make(map[string]any, len(specs))
	for _, sp := range specs {
		switch sp.Type {
		case configFieldBoolean:
			out[sp.Key] = boolVals[sp.Key]
		case configFieldStringArray:
			raw := strVals[sp.Key]
			lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
			items := make([]string, 0, len(lines))
			for _, line := range lines {
				trimmed := strings.TrimSpace(line)
				if trimmed == "" {
					continue
				}
				items = append(items, trimmed)
			}
			if len(items) > 0 {
				out[sp.Key] = items
			}
		case configFieldInteger:
			raw := strings.TrimSpace(strVals[sp.Key])
			if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
				out[sp.Key] = n
			}
		case configFieldNumber:
			raw := strings.TrimSpace(strVals[sp.Key])
			if f, err := strconv.ParseFloat(raw, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
				out[sp.Key] = f
			}
		case configFieldJSON:
			raw := strings.TrimSpace(strVals[sp.Key])
			if raw != "" {
				var parsed any
				if err := json.Unmarshal([]byte(raw), &parsed); err == nil {
					out[sp.Key] = parsed
				}
			}
		default:
			if v := strings.TrimSpace(strVals[sp.Key]); v != "" {
				out[sp.Key] = v
			}
		}
	}
	return out
}

type runtimeLimitDisplayItem struct {
	Label string
	Value string
}

func effectiveManifestLimits(limits plugins.ManifestLimits) (runTimeout time.Duration, maxRespBytes int64, memLimitBytes int64, maxReturnBytes int) {
	runTimeout = plugins.DefaultRunTimeout
	if limits.RunTimeoutMS > 0 {
		d := time.Duration(limits.RunTimeoutMS) * time.Millisecond
		if d > plugins.MaxRunTimeout {
			d = plugins.MaxRunTimeout
		}
		runTimeout = d
	}
	maxRespBytes = plugins.DefaultMaxResponseBytes
	if limits.MaxResponseBytes > 0 {
		v := limits.MaxResponseBytes
		if v > plugins.MaxResponseBytesCeiling {
			v = plugins.MaxResponseBytesCeiling
		}
		maxRespBytes = v
	}
	memLimitBytes = plugins.DefaultMemoryLimitBytes
	if limits.MemoryLimitBytes > 0 {
		v := limits.MemoryLimitBytes
		if v > plugins.MaxMemoryLimitBytes {
			v = plugins.MaxMemoryLimitBytes
		}
		memLimitBytes = v
	}
	maxReturnBytes = plugins.DefaultMaxReturnBytes
	if limits.MaxReturnBytes > 0 {
		v := limits.MaxReturnBytes
		if v > plugins.MaxReturnBytesCeiling {
			v = plugins.MaxReturnBytesCeiling
		}
		maxReturnBytes = v
	}
	return runTimeout, maxRespBytes, memLimitBytes, maxReturnBytes
}

// formatNonDefaultRuntimeLimits returns human-readable items for every effective runtime budget
// in limits that differs from host defaults (PR-M6-1a F2).
func formatNonDefaultRuntimeLimits(limits plugins.ManifestLimits) []runtimeLimitDisplayItem {
	runTimeout, maxRespBytes, memLimitBytes, maxReturnBytes := effectiveManifestLimits(limits)
	var items []runtimeLimitDisplayItem
	if runTimeout != plugins.DefaultRunTimeout {
		items = append(items, runtimeLimitDisplayItem{
			Label: "单次运行超时",
			Value: fmt.Sprintf("%s（默认 %s）", formatLimitDuration(runTimeout), formatLimitDuration(plugins.DefaultRunTimeout)),
		})
	}
	if maxRespBytes != plugins.DefaultMaxResponseBytes {
		items = append(items, runtimeLimitDisplayItem{
			Label: "单次响应体上限",
			Value: fmt.Sprintf("%s（默认 %s）", formatLimitBytes(maxRespBytes), formatLimitBytes(plugins.DefaultMaxResponseBytes)),
		})
	}
	if memLimitBytes != plugins.DefaultMemoryLimitBytes {
		items = append(items, runtimeLimitDisplayItem{
			Label: "沙箱内存上限",
			Value: fmt.Sprintf("%s（默认 %s）", formatLimitBytes(memLimitBytes), formatLimitBytes(plugins.DefaultMemoryLimitBytes)),
		})
	}
	if maxReturnBytes != plugins.DefaultMaxReturnBytes {
		items = append(items, runtimeLimitDisplayItem{
			Label: "单次返回值上限",
			Value: fmt.Sprintf("%s（默认 %s）", formatLimitBytes(int64(maxReturnBytes)), formatLimitBytes(int64(plugins.DefaultMaxReturnBytes))),
		})
	}
	return items
}

func formatLimitDuration(d time.Duration) string {
	if d%time.Second == 0 {
		return fmt.Sprintf("%d 秒", d/time.Second)
	}
	return fmt.Sprintf("%d ms", d.Milliseconds())
}

func formatLimitBytes(n int64) string {
	const (
		kib = 1024
		mib = 1024 * 1024
	)
	switch {
	case n >= mib && n%mib == 0:
		return fmt.Sprintf("%d MiB", n/mib)
	case n >= mib:
		return fmt.Sprintf("%.2f MiB", float64(n)/float64(mib))
	case n >= kib && n%kib == 0:
		return fmt.Sprintf("%d KiB", n/kib)
	default:
		return fmt.Sprintf("%d B", n)
	}
}

type derivedTargetsDiff struct {
	NewHosts           []string
	NewLoopbackAddrs   []string
	NewAuthEndpoints   []string
	NewAuthBindingKeys []string
	NewIMAPEndpoint    string
	IMAPSecretRef      string
	NeedsApproval      bool
	DerivedFingerprint string
}

// computeDerivedTargetsDiff uses the single canonical plugins.PreviewDerivedTargets entry point
// (matching backend normalization and resolution identically) to inspect whether nextCfg derives
// any host, exact loopback ip:port, or config-derived auth binding not already approved, and
// captures the canonical SHA-256 DerivedFingerprint for backend binding (N1).
func computeDerivedTargetsDiff(
	manifest *plugins.Manifest,
	currentApproval *plugins.ApprovalRecord,
	nextCfg map[string]any,
) (derivedTargetsDiff, error) {
	if manifest == nil || currentApproval == nil {
		return derivedTargetsDiff{}, nil
	}
	preview, err := plugins.PreviewDerivedTargets(manifest, nextCfg)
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
		approvedAuthKeys[plugins.CanonicalAuthBindingKey(b)] = struct{}{}
	}

	var diff derivedTargetsDiff
	for _, h := range preview.Hosts {
		if _, ok := approvedHosts[strings.ToLower(strings.TrimSpace(h))]; !ok {
			diff.NewHosts = append(diff.NewHosts, h)
		}
	}
	for _, a := range preview.Loopbacks {
		if _, ok := approvedLoops[strings.ToLower(strings.TrimSpace(a))]; !ok {
			diff.NewLoopbackAddrs = append(diff.NewLoopbackAddrs, a)
		}
	}
	for _, b := range preview.AuthBindings {
		key := plugins.CanonicalAuthBindingKey(b)
		if _, ok := approvedAuthKeys[key]; !ok {
			diff.NewAuthEndpoints = append(diff.NewAuthEndpoints, formatDerivedAuthEndpointSummary(b))
			diff.NewAuthBindingKeys = append(diff.NewAuthBindingKeys, key)
		}
	}
	if preview.IMAPEndpoint != nil {
		if currentApproval.ApprovedIMAPEndpoint == nil || *currentApproval.ApprovedIMAPEndpoint != *preview.IMAPEndpoint {
			diff.NewIMAPEndpoint = fmt.Sprintf("imaps://%s:%d", preview.IMAPEndpoint.Host, preview.IMAPEndpoint.Port)
			diff.IMAPSecretRef = preview.IMAPEndpoint.SecretRef
		}
	}
	slices.Sort(diff.NewHosts)
	slices.Sort(diff.NewLoopbackAddrs)
	slices.Sort(diff.NewAuthEndpoints)
	slices.Sort(diff.NewAuthBindingKeys)
	diff.NeedsApproval = len(diff.NewHosts) > 0 || len(diff.NewLoopbackAddrs) > 0 || len(diff.NewAuthEndpoints) > 0 || len(diff.NewAuthBindingKeys) > 0 || diff.NewIMAPEndpoint != ""
	diff.DerivedFingerprint = preview.Fingerprint
	return diff, nil
}

// Fingerprint returns the canonical SHA-256 derived-targets fingerprint from
// plugins.PreviewDerivedTargets when approval is required, binding both the UI
// confirmation checkbox and backend UpdatePluginConfig verification to the exact
// same reviewed snapshot (R3 / N1).
func (d derivedTargetsDiff) Fingerprint() string {
	if !d.NeedsApproval {
		return ""
	}
	return d.DerivedFingerprint
}

func formatDerivedAuthEndpointSummary(b plugins.AuthBinding) string {
	n := normalizeBindingForDisplay(b)
	var pathDesc []string
	if len(n.ExactPaths) > 0 {
		pathDesc = append(pathDesc, "精确="+strings.Join(n.ExactPaths, ","))
	}
	if len(n.PathPrefixes) > 0 {
		pathDesc = append(pathDesc, "前缀="+strings.Join(n.PathPrefixes, ","))
	}
	if len(pathDesc) == 0 {
		pathDesc = append(pathDesc, "/")
	}
	secretDesc := n.SecretRef
	if n.Optional {
		secretDesc += "(可选)"
	}
	summary := fmt.Sprintf("%s %s://%s:%s [%s] 凭据=%s",
		strings.Join(n.Methods, "/"),
		n.Scheme,
		n.Host,
		n.Port,
		strings.Join(pathDesc, "; "),
		secretDesc,
	)
	if n.RequirePublicOnly {
		summary += " [仅公开仓]"
	}
	return summary
}

func normalizeBindingForDisplay(b plugins.AuthBinding) plugins.AuthBinding {
	return plugins.NormalizeAuthBinding(b)
}

func canonicalAuthBindingKey(b plugins.AuthBinding) string {
	return plugins.CanonicalAuthBindingKey(b)
}

// formatAuthBindingDetail renders every component of a normalized 5-tuple AuthBinding
// for explicit user review in the Static Manifest Permission Review and Reauthorize modals (R2).
func formatAuthBindingDetail(b plugins.AuthBinding) string {
	n := normalizeBindingForDisplay(b)
	var target string
	switch {
	case n.FromConfigKey != "":
		target = fmt.Sprintf("配置派生(%s)", n.FromConfigKey)
	case n.RepoConfigKey != "":
		target = fmt.Sprintf("%s://%s:%s（仓库配置派生：%s）", n.Scheme, n.Host, n.Port, n.RepoConfigKey)
	default:
		target = fmt.Sprintf("%s://%s:%s", n.Scheme, n.Host, n.Port)
	}

	var pathParts []string
	if len(n.RepoStreams) > 0 {
		pathParts = append(pathParts, "仓库流白名单="+strings.Join(n.RepoStreams, ", "))
	}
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

	secretPart := fmt.Sprintf("凭据=%s", n.SecretRef)
	if n.Optional {
		secretPart += "（可选，未配置时匿名访问）"
	}

	parts := []string{
		secretPart,
		fmt.Sprintf("目标=%s", target),
		fmt.Sprintf("方法=%s", strings.Join(n.Methods, "/")),
	}
	if n.RequirePublicOnly {
		parts = append(parts, "可见性约束=仅限公开仓库")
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

// isSecretSlotOptional reports whether secretRef can be safely left empty according to the
// plugin manifest:
//  1. Any required auth_binding (optional == false) referencing secretRef always wins -> false.
//  2. Explicit inclusion in permissions.optional_secrets -> true.
//  3. Otherwise, true only when at least one auth_binding references secretRef and all of them
//     mark optional == true. Pure crypto_hmac_secrets without optional_secrets conservatively
//     default to false.
func isSecretSlotOptional(m *plugins.Manifest, secretRef string) bool {
	if m == nil || strings.TrimSpace(secretRef) == "" {
		return false
	}
	if m.Permissions.IMAP != nil && m.Permissions.IMAP.SecretRef == secretRef {
		return false
	}
	matchedBinding := false
	for _, b := range m.Permissions.AuthBindings {
		if b.SecretRef == secretRef {
			matchedBinding = true
			if !b.Optional {
				return false
			}
		}
	}
	if slices.Contains(m.Permissions.OptionalSecrets, secretRef) {
		return true
	}
	return matchedBinding
}

func shortDigest(hexStr string) string {
	s := strings.TrimSpace(hexStr)
	if len(s) <= 16 {
		return s
	}
	return s[:12] + "…" + s[len(s)-6:]
}

const maxUserVisibleSummaryRunes = 600

// sanitizeUserVisibleSummary strips internal protocol URIs, raw field names, embedded credentials,
// and control characters from runtime diagnostic strings before rendering them in user-facing UI surfaces.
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
	clean := sanitizeUntrustedText(replacer.Replace(raw))
	runes := []rune(clean)
	if len(runes) > maxUserVisibleSummaryRunes {
		return string(runes[:maxUserVisibleSummaryRunes]) + "…"
	}
	return clean
}
