package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/LoTwT/postperch/apps/desktop/internal/domain"
)

// GetNetworkSettings reads desktop-wide network proxy and TUN Fake-IP settings from app_settings,
// falling back to domain.DefaultNetworkSettings() for any unset key.
func (s *SQLiteStore) GetNetworkSettings(ctx context.Context) (domain.NetworkSettings, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	settings := domain.DefaultNetworkSettings()
	rows, err := s.db.QueryContext(
		ctx,
		`SELECT key, value FROM app_settings WHERE key IN (?, ?, ?)`,
		domain.SettingKeyNetworkProxyMode,
		domain.SettingKeyNetworkProxyURL,
		domain.SettingKeyNetworkAllowTUNFakeIP,
	)
	if err != nil {
		return settings, fmt.Errorf("read network settings: %w", err)
	}
	defer func() {
		_ = rows.Close()
	}()

	for rows.Next() {
		var key, val string
		if err := rows.Scan(&key, &val); err != nil {
			return settings, fmt.Errorf("scan network setting: %w", err)
		}
		switch key {
		case domain.SettingKeyNetworkProxyMode:
			mode := domain.NetworkProxyMode(strings.ToLower(strings.TrimSpace(val)))
			if mode.IsValid() {
				settings.ProxyMode = mode
			}
		case domain.SettingKeyNetworkProxyURL:
			if val == "" {
				settings.ProxyURL = ""
			} else if clean, vErr := domain.ValidateManualProxyURL(val); vErr == nil {
				settings.ProxyURL = clean
			}
		case domain.SettingKeyNetworkAllowTUNFakeIP:
			if b, pErr := strconv.ParseBool(strings.TrimSpace(val)); pErr == nil {
				settings.AllowTUNFakeIP = b
			}
		}
	}
	if err := rows.Err(); err != nil {
		return settings, fmt.Errorf("iterate network settings: %w", err)
	}
	// If persisted mode is manual but URL is empty/invalid (e.g. corrupt DB edit), safely fall back to system.
	if settings.ProxyMode == domain.NetworkProxyModeManual && settings.ProxyURL == "" {
		settings.ProxyMode = domain.NetworkProxyModeSystem
	}
	return settings, nil
}

// SetNetworkSettings validates and atomically persists desktop network settings in app_settings.
func (s *SQLiteStore) SetNetworkSettings(ctx context.Context, in domain.NetworkSettings) (domain.NetworkSettings, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	validated, err := domain.ValidateNetworkSettings(in)
	if err != nil {
		return domain.NetworkSettings{}, err
	}

	err = s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		nowISO := domain.FormatUTC(s.clock.Now())
		entries := []struct {
			key   string
			value string
		}{
			{domain.SettingKeyNetworkProxyMode, string(validated.ProxyMode)},
			{domain.SettingKeyNetworkProxyURL, validated.ProxyURL},
			{domain.SettingKeyNetworkAllowTUNFakeIP, strconv.FormatBool(validated.AllowTUNFakeIP)},
		}
		for _, e := range entries {
			if _, execErr := wtx.conn.ExecContext(
				ctx,
				`INSERT INTO app_settings (key, value, updated_at)
				 VALUES (?, ?, ?)
				 ON CONFLICT(key) DO UPDATE SET
				   value = excluded.value,
				   updated_at = excluded.updated_at`,
				e.key,
				e.value,
				nowISO,
			); execErr != nil {
				return fmt.Errorf("upsert app_settings %q: %w", e.key, execErr)
			}
		}
		return nil
	})
	if err != nil {
		return domain.NetworkSettings{}, err
	}
	return validated, nil
}

// GetMCPExcludedSourceKeys returns the deterministic sorted, deduplicated list of source_keys
// hidden from external MCP tools (stored in app_settings under mcp_excluded_source_keys).
func (s *SQLiteStore) GetMCPExcludedSourceKeys(ctx context.Context) ([]string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var keys []string
	err := s.withReadTx(ctx, func(ctx context.Context, conn *sql.Conn) error {
		var readErr error
		keys, readErr = readMCPExcludedSourceKeysTx(ctx, conn)
		return readErr
	})
	if err != nil {
		return nil, err
	}
	return keys, nil
}

// SetSourceMCPExcluded atomically adds or removes sourceKey from mcp_excluded_source_keys in
// app_settings and returns the updated sorted, deduplicated exclusion list.
func (s *SQLiteStore) SetSourceMCPExcluded(ctx context.Context, sourceKey string, excluded bool) ([]string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	trimmed := strings.TrimSpace(sourceKey)
	if trimmed == "" {
		return nil, domain.InvalidArgument("source_key must be a non-empty string")
	}

	var updated []string
	err := s.withImmediateTx(ctx, func(ctx context.Context, wtx *writeTx) error {
		cur, err := readMCPExcludedSourceKeysTx(ctx, wtx.conn)
		if err != nil {
			return err
		}
		nowISO := domain.FormatUTC(s.clock.Now())
		next := make([]string, 0, len(cur)+1)
		found := false
		for _, k := range cur {
			if k == trimmed {
				found = true
				if excluded {
					next = append(next, k)
				}
				continue
			}
			next = append(next, k)
		}
		if excluded && !found {
			next = append(next, trimmed)
		}
		next = normalizeSortedUniqueStrings(next)
		if err := writeMCPExcludedSourceKeysTx(ctx, wtx.conn, next, nowISO); err != nil {
			return err
		}
		updated = next
		return nil
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

func readMCPExcludedSourceKeysTx(ctx context.Context, conn *sql.Conn) ([]string, error) {
	var raw string
	err := conn.QueryRowContext(
		ctx,
		`SELECT value FROM app_settings WHERE key = ?`,
		domain.SettingKeyMCPExcludedSourceKeys,
	).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return []string{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", domain.SettingKeyMCPExcludedSourceKeys, err)
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return []string{}, nil
	}
	var parsed []string
	if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
		return nil, fmt.Errorf("decode %s: %w", domain.SettingKeyMCPExcludedSourceKeys, err)
	}
	return normalizeSortedUniqueStrings(parsed), nil
}

func addMCPExcludedSourceKeyTx(ctx context.Context, conn *sql.Conn, sourceKey, nowISO string) error {
	trimmed := strings.TrimSpace(sourceKey)
	if trimmed == "" {
		return nil
	}
	cur, err := readMCPExcludedSourceKeysTx(ctx, conn)
	if err != nil {
		return err
	}
	if slices.Contains(cur, trimmed) {
		return nil
	}
	next := normalizeSortedUniqueStrings(append(cur, trimmed))
	return writeMCPExcludedSourceKeysTx(ctx, conn, next, nowISO)
}

func writeMCPExcludedSourceKeysTx(ctx context.Context, conn *sql.Conn, keys []string, nowISO string) error {
	normalized := normalizeSortedUniqueStrings(keys)
	encoded, err := json.Marshal(normalized)
	if err != nil {
		return fmt.Errorf("encode %s: %w", domain.SettingKeyMCPExcludedSourceKeys, err)
	}
	if _, err := conn.ExecContext(
		ctx,
		`INSERT INTO app_settings (key, value, updated_at)
		 VALUES (?, ?, ?)
		 ON CONFLICT(key) DO UPDATE SET
		   value = excluded.value,
		   updated_at = excluded.updated_at`,
		domain.SettingKeyMCPExcludedSourceKeys,
		string(encoded),
		nowISO,
	); err != nil {
		return fmt.Errorf("upsert app_settings %q: %w", domain.SettingKeyMCPExcludedSourceKeys, err)
	}
	return nil
}

func normalizeSortedUniqueStrings(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	slices.Sort(out)
	return out
}
