package domain

import (
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"unicode"
)

// NetworkProxyMode selects how plugin outbound HTTP requests resolve an upstream proxy.
type NetworkProxyMode string

const (
	NetworkProxyModeSystem NetworkProxyMode = "system"
	NetworkProxyModeManual NetworkProxyMode = "manual"
	NetworkProxyModeDirect NetworkProxyMode = "direct"
)

// Persisted app_settings keys for desktop network configuration and MCP privacy isolation.
const (
	SettingKeyNetworkProxyMode      = "network_proxy_mode"
	SettingKeyNetworkProxyURL       = "network_proxy_url"
	SettingKeyNetworkAllowTUNFakeIP = "network_allow_tun_fake_ip"
	SettingKeyMCPExcludedSourceKeys = "mcp_excluded_source_keys"
)

func (m NetworkProxyMode) IsValid() bool {
	switch m {
	case NetworkProxyModeSystem, NetworkProxyModeManual, NetworkProxyModeDirect:
		return true
	default:
		return false
	}
}

// NetworkSettings stores desktop-wide plugin network proxy and TUN Fake-IP settings.
// Manual proxy URLs MUST NOT carry embedded userinfo credentials (SQLite zero-plaintext-credentials rule).
type NetworkSettings struct {
	ProxyMode      NetworkProxyMode `json:"network_proxy_mode"`
	ProxyURL       string           `json:"network_proxy_url"`
	AllowTUNFakeIP bool             `json:"network_allow_tun_fake_ip"`
}

// DefaultNetworkSettings returns the default desktop network settings:
// follow system proxy (with environment fallback) and allow TUN Fake-IP (198.18.0.0/15) for allowlisted HTTPS domains.
func DefaultNetworkSettings() NetworkSettings {
	return NetworkSettings{
		ProxyMode:      NetworkProxyModeSystem,
		ProxyURL:       "",
		AllowTUNFakeIP: true,
	}
}

// ValidateNetworkSettings validates and normalizes desktop NetworkSettings before persistence or runtime use.
func ValidateNetworkSettings(in NetworkSettings) (NetworkSettings, error) {
	mode := NetworkProxyMode(strings.ToLower(strings.TrimSpace(string(in.ProxyMode))))
	if !mode.IsValid() {
		return NetworkSettings{}, InvalidArgument(fmt.Sprintf("network_proxy_mode must be %q, %q, or %q", NetworkProxyModeSystem, NetworkProxyModeManual, NetworkProxyModeDirect))
	}

	rawURL := in.ProxyURL
	var normalizedURL string
	if mode == NetworkProxyModeManual {
		if rawURL == "" {
			return NetworkSettings{}, InvalidArgument("手动代理模式下必须填写代理地址（例如 http://127.0.0.1:7890 或 socks5://127.0.0.1:7891）")
		}
		var err error
		normalizedURL, err = ValidateManualProxyURL(rawURL)
		if err != nil {
			return NetworkSettings{}, err
		}
	} else if rawURL != "" {
		// Validate any non-empty URL even when mode is system/direct so invalid URLs or embedded
		// user:pass@ credentials can never be written into SQLite.
		var err error
		normalizedURL, err = ValidateManualProxyURL(rawURL)
		if err != nil {
			return NetworkSettings{}, err
		}
	}

	return NetworkSettings{
		ProxyMode:      mode,
		ProxyURL:       normalizedURL,
		AllowTUNFakeIP: in.AllowTUNFakeIP,
	}, nil
}

// ValidateManualProxyURL strictly validates a manual proxy URL:
//   - No whitespace or control characters (including newlines)
//   - Scheme must be http, https, socks5, or socks5h
//   - Must have a valid host and numeric port (1..65535)
//   - Must NOT contain embedded credentials (user:pass@ or user@)
//   - Must NOT contain non-root path, query string, or fragment
func ValidateManualProxyURL(raw string) (string, error) {
	if raw == "" {
		return "", InvalidArgument("代理地址不能为空")
	}
	for _, r := range raw {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return "", InvalidArgument("代理地址不能包含空格、制表符或换行等空白控制字符")
		}
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", InvalidArgument("代理地址格式无效，请使用 http://、https://、socks5:// 或 socks5h:// 开头并包含主机与端口")
	}
	if u.Opaque != "" {
		return "", InvalidArgument("代理地址格式无效，必须使用标准 scheme://host:port 形式")
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return "", InvalidArgument(fmt.Sprintf("不支持的代理协议 %q，仅允许 http、https、socks5 或 socks5h", u.Scheme))
	}
	if u.User != nil {
		return "", InvalidArgument("代理地址禁止携带账号密码（user:pass@），桌面数据库严禁保存明文凭据")
	}
	prefix := scheme + "://"
	if len(raw) < len(prefix) || !strings.EqualFold(raw[:len(prefix)], prefix) {
		return "", InvalidArgument("代理地址格式无效，必须使用标准 scheme://host:port 形式")
	}
	// Defensively reject bare "@" in authority (e.g. http://@127.0.0.1:7890) as well.
	afterScheme := raw[len(prefix):]
	authorityEnd := strings.IndexAny(afterScheme, "/?#")
	authority := afterScheme
	if authorityEnd >= 0 {
		authority = afterScheme[:authorityEnd]
	}
	if strings.Contains(authority, "@") {
		return "", InvalidArgument("代理地址禁止携带账号密码（user:pass@），桌面数据库严禁保存明文凭据")
	}

	host := u.Hostname()
	if host == "" {
		return "", InvalidArgument("代理地址必须包含有效的主机名或 IP")
	}
	portStr := u.Port()
	if portStr == "" {
		return "", InvalidArgument("代理地址必须显式指定端口号（1–65535）")
	}
	portNum, err := strconv.Atoi(portStr)
	if err != nil || portNum < 1 || portNum > 65535 {
		return "", InvalidArgument(fmt.Sprintf("代理端口 %q 无效，必须为 1–65535 之间的整数", portStr))
	}
	if u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return "", InvalidArgument("代理地址仅允许协议、主机与端口（不能包含路径、查询参数或片段）")
	}

	return fmt.Sprintf("%s://%s", scheme, net.JoinHostPort(host, strconv.Itoa(portNum))), nil
}
