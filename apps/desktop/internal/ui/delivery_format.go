package ui

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
	s "github.com/egoist/mygo/style"
)

const maxSanitizedPayloadRunes = 12000

var (
	reInternalProtocolURI = regexp.MustCompile(`(?i)postperch://[^\s"'<>\]\)]+`)
	reAuthSchemeSecret    = regexp.MustCompile(`(?i)\b(Bearer|Basic)\s+(?:"[^"\r\n]*"|'[^'\r\n]*'|[A-Za-z0-9._~+/=-]{4,})`)
	reURLUserInfo         = regexp.MustCompile(`(?i)((?:https?|socks5h?)://)([^/\s?#"'\x60<>]+)@`)
	reHeaderLineSecret    = regexp.MustCompile(`(?i)\b(set-cookie|cookie|authorization|proxy-authorization|x-api-key|api[-_]?key)\s*:\s*([^\r\n]+)`)
	reInlineKeySecret     = regexp.MustCompile(`(?i)\b(x-api-key|api[-_]?key|access[-_]?token|refresh[-_]?token|id[-_]?token|client[-_]?secret|webhook[-_]?secret|signing[-_]?secret|private[-_]?key|set[-_]?cookie|cookie|authorization|secret|password|passwd|token)\s*([=:])\s*(?:"[^"\r\n]*"|'[^'\r\n]*'|[^\s,"';\)\}\]]+)`)
)

type deliveryBadgePalette struct {
	Label string
	Fg    s.Color
	Bg    s.Color
}

func deliveryStatusPalette(st domain.DeliveryStatus) deliveryBadgePalette {
	switch st {
	case domain.DeliveryStatusDelivered:
		return deliveryBadgePalette{
			Label: "已送达",
			Fg:    paperSky.SuccessFg,
			Bg:    paperSky.SuccessBg,
		}
	case domain.DeliveryStatusUnknown:
		return deliveryBadgePalette{
			Label: "结果未知",
			Fg:    paperSky.WarningFg,
			Bg:    paperSky.WarningBg,
		}
	case domain.DeliveryStatusFailed:
		return deliveryBadgePalette{
			Label: "失败",
			Fg:    paperSky.DangerFg,
			Bg:    paperSky.DangerBg,
		}
	case domain.DeliveryStatusClaimed:
		return deliveryBadgePalette{
			Label: "发送中",
			Fg:    paperSky.TextAccent,
			Bg:    paperSky.AccentSoft,
		}
	case domain.DeliveryStatusPending:
		return deliveryBadgePalette{
			Label: "待发送",
			Fg:    paperSky.AgentFg,
			Bg:    paperSky.AgentBg,
		}
	default:
		return deliveryBadgePalette{
			Label: string(st),
			Fg:    paperSky.AgentFg,
			Bg:    paperSky.AgentBg,
		}
	}
}

func formatDeliveryStatusLabel(st domain.DeliveryStatus) string {
	return deliveryStatusPalette(st).Label
}

func formatIdempotencyLabel(idem domain.TargetIdempotency) string {
	switch idem {
	case domain.TargetIdempotencyDeliveryID:
		return "支持幂等重试"
	case domain.TargetIdempotencyUnknown:
		return "非幂等（不自动重试）"
	default:
		return string(idem)
	}
}

func formatFinalizedByLabel(fb *domain.FinalizedBy) string {
	if fb == nil {
		return "进行中"
	}
	switch *fb {
	case domain.FinalizedBySender:
		return "发送端回执"
	case domain.FinalizedByLeaseExpired:
		return "租约超时结算"
	case domain.FinalizedBySystem:
		return "系统结算"
	default:
		return string(*fb)
	}
}

func formatTargetDisplayName(
	targetID string,
	instanceID string,
	targets []domain.TargetConfig,
	pluginNames map[string]string,
) string {
	var matched *domain.TargetConfig
	for i := range targets {
		if instanceID != "" && targets[i].InstanceID == instanceID {
			matched = &targets[i]
			break
		}
	}
	if matched == nil {
		for i := range targets {
			if targets[i].TargetID == targetID && targets[i].DeletedAt == nil {
				matched = &targets[i]
				break
			}
		}
	}
	if matched != nil {
		if name := extractDestinationDisplayName(matched.DestinationMetaJSON); name != "" {
			return name
		}
		if matched.PluginInstanceID != "" {
			if pname := strings.TrimSpace(pluginNames[matched.PluginInstanceID]); pname != "" {
				return pname
			}
		}
		if matched.TargetID != "" {
			return matched.TargetID
		}
	}
	if targetID != "" {
		return targetID
	}
	return "未命名目标"
}

func extractDestinationDisplayName(meta json.RawMessage) string {
	if len(meta) == 0 {
		return ""
	}
	var obj map[string]any
	if err := json.Unmarshal(meta, &obj); err != nil {
		return ""
	}
	for _, key := range []string{"display_name", "name", "label"} {
		if v, ok := obj[key].(string); ok && strings.TrimSpace(v) != "" {
			return sanitizeUntrustedText(strings.TrimSpace(v))
		}
	}
	return ""
}

// describeTargetConfigVersion compares a delivery's bound target snapshot (R5-a)
// against live target_configs to give the user clear version/tombstone context.
func describeTargetConfigVersion(
	del domain.Delivery,
	boundTarget *domain.TargetConfig,
	activeTarget *domain.TargetConfig,
) (string, bool) {
	if boundTarget == nil {
		if activeTarget != nil {
			return fmt.Sprintf("原目标实例已替换（交付绑定 v%d，当前活跃目标 v%d）", del.ConfigRevision, activeTarget.ConfigRevision), true
		}
		return fmt.Sprintf("目标已删除（交付绑定配置 v%d）", del.ConfigRevision), true
	}
	if boundTarget.DeletedAt != nil {
		if activeTarget != nil && activeTarget.InstanceID != boundTarget.InstanceID {
			return fmt.Sprintf("原目标已删除并重建（交付绑定 v%d，当前活跃目标为新实例 v%d）", del.ConfigRevision, activeTarget.ConfigRevision), true
		}
		return fmt.Sprintf("目标已删除（交付绑定配置 v%d）", del.ConfigRevision), true
	}
	if boundTarget.ConfigRevision != del.ConfigRevision {
		return fmt.Sprintf("交付绑定配置 v%d，当前目标已更新至 v%d", del.ConfigRevision, boundTarget.ConfigRevision), true
	}
	return fmt.Sprintf("配置版本 v%d（与当前目标一致）", del.ConfigRevision), false
}

type deliveryStatusCount struct {
	Status domain.DeliveryStatus
	Count  int
}

func summarizeMessageDeliveries(deliveries []domain.Delivery) []deliveryStatusCount {
	order := []domain.DeliveryStatus{
		domain.DeliveryStatusUnknown,
		domain.DeliveryStatusFailed,
		domain.DeliveryStatusClaimed,
		domain.DeliveryStatusPending,
		domain.DeliveryStatusDelivered,
	}
	counts := make(map[domain.DeliveryStatus]int, len(order))
	for _, d := range deliveries {
		counts[d.Status]++
	}
	out := make([]deliveryStatusCount, 0, len(order))
	for _, st := range order {
		if n := counts[st]; n > 0 {
			out = append(out, deliveryStatusCount{Status: st, Count: n})
		}
	}
	return out
}

func formatShortID(id string) string {
	if len(id) <= 14 {
		return id
	}
	return id[:8] + "…" + id[len(id)-4:]
}

func isSensitiveJSONKey(key string) bool {
	lower := strings.ToLower(strings.TrimSpace(key))
	if lower == "" {
		return false
	}
	normalized := strings.ReplaceAll(lower, "-", "_")
	exact := map[string]struct{}{
		"authorization":       {},
		"proxy_authorization": {},
		"token":               {},
		"access_token":        {},
		"refresh_token":       {},
		"id_token":            {},
		"api_key":             {},
		"apikey":              {},
		"x_api_key":           {},
		"secret":              {},
		"client_secret":       {},
		"webhook_secret":      {},
		"signing_secret":      {},
		"password":            {},
		"passwd":              {},
		"cookie":              {},
		"set_cookie":          {},
		"credential":          {},
		"credentials":         {},
		"private_key":         {},
		"bearer":              {},
	}
	if _, ok := exact[normalized]; ok {
		return true
	}
	for _, substr := range []string{
		"secret",
		"token",
		"password",
		"passwd",
		"api_key",
		"apikey",
		"private_key",
		"authorization",
		"credential",
		"cookie",
		"bearer",
	} {
		if strings.Contains(normalized, substr) {
			return true
		}
	}
	return false
}

// sanitizeUntrustedText strips unsafe control bytes and defensively redacts
// internal protocol paths (postperch://...) and leaked credentials/tokens.
func sanitizeUntrustedText(raw string) string {
	if raw == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		if r == '\r' {
			continue
		}
		if r == '\n' || r == '\t' || !unicode.IsControl(r) {
			b.WriteRune(r)
		}
	}
	clean := b.String()
	clean = reInternalProtocolURI.ReplaceAllString(clean, "[内部资源路径已隐藏]")
	clean = reURLUserInfo.ReplaceAllString(clean, "${1}[已脱敏]@")
	clean = reAuthSchemeSecret.ReplaceAllString(clean, "$1 [已脱敏]")
	clean = reHeaderLineSecret.ReplaceAllString(clean, "$1: [已脱敏]")
	clean = reInlineKeySecret.ReplaceAllString(clean, "$1$2[已脱敏]")

	runes := []rune(clean)
	if len(runes) > maxSanitizedPayloadRunes {
		return string(runes[:maxSanitizedPayloadRunes]) + "\n…（内容过长，已截断展示）"
	}
	return clean
}

func redactJSONValue(v any) any {
	switch val := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(val))
		for k, item := range val {
			sensitive := isSensitiveJSONKey(k)
			safeKey := sanitizeUntrustedText(k)
			if safeKey == "" {
				safeKey = k
			}
			if _, exists := out[safeKey]; exists {
				for idx := 2; ; idx++ {
					cand := fmt.Sprintf("%s#%d", safeKey, idx)
					if _, dup := out[cand]; !dup {
						safeKey = cand
						break
					}
				}
			}
			if sensitive {
				out[safeKey] = "[已脱敏]"
				continue
			}
			out[safeKey] = redactJSONValue(item)
		}
		return out
	case []any:
		out := make([]any, len(val))
		for i, item := range val {
			out[i] = redactJSONValue(item)
		}
		return out
	case string:
		return sanitizeUntrustedText(val)
	default:
		return val
	}
}

// formatSafeDeliveryJSON parses arbitrary-precision JSON (preserving big integers via UseNumber),
// redacts any sensitive keys/tokens and internal protocol URIs, and formats as untrusted plain text.
func formatSafeDeliveryJSON(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ""
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var parsed any
	if err := dec.Decode(&parsed); err != nil {
		return sanitizeUntrustedText(string(trimmed))
	}
	redacted := redactJSONValue(parsed)
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(redacted); err != nil {
		return sanitizeUntrustedText(string(trimmed))
	}
	return strings.TrimRight(out.String(), "\n")
}

// summarizeDeliveryError builds a concise, safe plain-text error summary from error_json.
func summarizeDeliveryError(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ""
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		return sanitizeUntrustedText(string(trimmed))
	}
	code, _ := obj["code"].(string)
	msg, _ := obj["message"].(string)
	codeLabel := formatDeliveryErrorCode(code)
	safeMsg := sanitizeUntrustedText(strings.TrimSpace(msg))
	if codeLabel != "" && safeMsg != "" {
		return codeLabel + "：" + safeMsg
	}
	if safeMsg != "" {
		return safeMsg
	}
	if codeLabel != "" {
		return codeLabel
	}
	return formatSafeDeliveryJSON(trimmed)
}

func formatDeliveryErrorCode(code string) string {
	switch strings.TrimSpace(code) {
	case "":
		return ""
	case "lease_expired":
		return "租约超时"
	case "max_attempts_exceeded":
		return "达到最大重试次数"
	case "target_config_changed":
		return "目标配置已变更"
	case "target_deleted":
		return "目标已删除"
	case "delivery_abandoned":
		return "交付已中止"
	default:
		return sanitizeUntrustedText(code)
	}
}
