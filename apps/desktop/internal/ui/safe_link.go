package ui

import (
	"fmt"
	"net/url"
	"strings"
)

// ValidateSafeExternalURL verifies that raw is a well-formed http or https URL suitable
// for opening in the user's system browser. All other schemes (javascript:, file:, data:,
// mailto:, vbscript:, relative paths, or URLs containing control characters) are rejected.
func ValidateSafeExternalURL(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	if strings.ContainsAny(trimmed, "\r\n\x00\t") {
		return "", false
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", false
	}
	if u.Host == "" || u.Opaque != "" {
		return "", false
	}
	return u.String(), true
}

// OpenSafeExternalURL validates rawURL before delegating to opener (or fallback).
// Returns an error without invoking opener when the URL scheme is disallowed.
func OpenSafeExternalURL(rawURL string, opener func(string) error) error {
	safeURL, ok := ValidateSafeExternalURL(rawURL)
	if !ok {
		return fmt.Errorf("blocked unsafe external URL")
	}
	if opener == nil {
		return fmt.Errorf("external URL opener not configured")
	}
	return opener(safeURL)
}
