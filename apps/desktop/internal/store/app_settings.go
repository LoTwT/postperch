package store

import (
	"context"
	"fmt"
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
