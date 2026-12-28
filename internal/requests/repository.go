package requests

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/secret"
)

type Repository struct {
	pool    *pgxpool.Pool
	cipher  *secret.Cipher
	configs ConfigDecoder
}

func NewRepository(pool *pgxpool.Pool, cipher *secret.Cipher, configs ConfigDecoder) *Repository {
	return &Repository{pool: pool, cipher: cipher, configs: configs}
}

func apiKeyAAD(id string) string {
	return secret.RowAAD("request_integrations", "api_key_ref", id)
}

func (r *Repository) GetSettings(ctx context.Context) (Settings, error) {
	var s Settings
	err := r.pool.QueryRow(ctx, `
		SELECT requests_enabled, global_max_requests, global_window_days,
		       global_auto_approval_enabled, watchlist_requests, updated_at, revision
		FROM request_settings
		WHERE id = true
	`).Scan(&s.RequestsEnabled, &s.GlobalMaxRequests, &s.GlobalWindowDays, &s.GlobalAutoApprovalEnabled, &s.WatchlistRequests, &s.UpdatedAt, &s.Revision)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Settings{
				RequestsEnabled:           false,
				GlobalMaxRequests:         5,
				GlobalWindowDays:          7,
				GlobalAutoApprovalEnabled: false,
				WatchlistRequests:         true,
			}, nil
		}
		return Settings{}, fmt.Errorf("get request settings: %w", err)
	}
	return s, nil
}

func (r *Repository) updateSettings(ctx context.Context, exec requestExecutor, settings Settings, expected int64) (Settings, error) {
	if settings.GlobalWindowDays <= 0 {
		settings.GlobalWindowDays = 7
	}
	if settings.GlobalMaxRequests < 0 {
		settings.GlobalMaxRequests = 0
	}

	var s Settings
	err := exec.QueryRow(ctx, `
		INSERT INTO request_settings (
			id, requests_enabled, global_max_requests, global_window_days,
			global_auto_approval_enabled, watchlist_requests, updated_at
		)
		VALUES (true, $1, $2, $3, $4, $5, now())
		ON CONFLICT (id) DO UPDATE SET
			requests_enabled = EXCLUDED.requests_enabled,
			global_max_requests = EXCLUDED.global_max_requests,
			global_window_days = EXCLUDED.global_window_days,
			global_auto_approval_enabled = EXCLUDED.global_auto_approval_enabled,
			watchlist_requests = EXCLUDED.watchlist_requests,
			updated_at = now()
		WHERE $6::bigint = -1 OR request_settings.revision = $6
		RETURNING requests_enabled, global_max_requests, global_window_days,
		          global_auto_approval_enabled, watchlist_requests, updated_at, revision
	`, settings.RequestsEnabled, settings.GlobalMaxRequests, settings.GlobalWindowDays, settings.GlobalAutoApprovalEnabled, settings.WatchlistRequests, expected).
		Scan(&s.RequestsEnabled, &s.GlobalMaxRequests, &s.GlobalWindowDays, &s.GlobalAutoApprovalEnabled, &s.WatchlistRequests, &s.UpdatedAt, &s.Revision)
	if err != nil {
		return Settings{}, fmt.Errorf("update request settings: %w", err)
	}
	return s, nil
}

func (r *Repository) GetUserLimit(ctx context.Context, userID int) (*UserLimit, error) {
	var row UserLimit
	var max, window sql.NullInt64
	err := r.pool.QueryRow(ctx, `
		SELECT user_id, limit_mode, max_requests, window_days, approval_mode, updated_at, revision
		FROM request_user_limits
		WHERE user_id = $1
	`, userID).Scan(&row.UserID, &row.LimitMode, &max, &window, &row.ApprovalMode, &row.UpdatedAt, &row.Revision)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("get request user limit: %w", err)
	}
	if max.Valid {
		v := int(max.Int64)
		row.MaxRequests = &v
	}
	if window.Valid {
		v := int(window.Int64)
		row.WindowDays = &v
	}
	return &row, nil
}

func (r *Repository) upsertUserLimit(ctx context.Context, exec requestExecutor, limit UserLimit, expected int64) (*UserLimit, error) {
	var max, window any
	if limit.MaxRequests != nil {
		max = *limit.MaxRequests
	}
	if limit.WindowDays != nil {
		window = *limit.WindowDays
	}
	var row UserLimit
	var scannedMax, scannedWindow sql.NullInt64
	err := exec.QueryRow(ctx, `
		INSERT INTO request_user_limits (
			user_id, limit_mode, max_requests, window_days, approval_mode, updated_at
		)
		VALUES ($1, $2, $3, $4, $5, now())
		ON CONFLICT (user_id) DO UPDATE SET
			limit_mode = EXCLUDED.limit_mode,
			max_requests = EXCLUDED.max_requests,
			window_days = EXCLUDED.window_days,
			approval_mode = EXCLUDED.approval_mode,
			updated_at = now()
		WHERE $6::bigint = -1 OR request_user_limits.revision = $6
		RETURNING user_id, limit_mode, max_requests, window_days, approval_mode, updated_at, revision
	`, limit.UserID, limit.LimitMode, max, window, limit.ApprovalMode, expected).
		Scan(&row.UserID, &row.LimitMode, &scannedMax, &scannedWindow, &row.ApprovalMode, &row.UpdatedAt, &row.Revision)
	if err != nil {
		return nil, fmt.Errorf("upsert request user limit: %w", err)
	}
	if scannedMax.Valid {
		v := int(scannedMax.Int64)
		row.MaxRequests = &v
	}
	if scannedWindow.Valid {
		v := int(scannedWindow.Int64)
		row.WindowDays = &v
	}
	return &row, nil
}

type requestExecutor interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

const integrationColumns = `id, name, enabled, base_url, api_key_ref,
	updated_at, capability_id, installation_id, supported_media_types, plugin_config, revision`

const integrationSource = ` FROM request_integrations i
 LEFT JOIN plugin_installations p ON p.id = i.installation_id AND p.plugin_id = i.plugin_id
 LEFT JOIN plugin_runtime_configs cfg ON cfg.id = i.imported_config_id AND cfg.plugin_installation_id = p.id AND p.enabled`

// ListIntegrations supplies the connection pickers for autoscan and issue
// trackers. Leave legacy keys unread. Imported entries must still point to
// the original address and have a usable key. Neither leaves the repository.
func (r *Repository) ListIntegrations(ctx context.Context) ([]Integration, error) {
	rows, err := r.pool.Query(ctx, `SELECT i.id, i.name, i.enabled, i.installation_id,
		i.imported_config_id IS NOT NULL, i.base_url, cfg.plugin_installation_id, cfg.config_key, cfg.config_value,
		jsonb_strip_nulls(jsonb_build_object('service_kind', i.plugin_config->'service_kind'))`+integrationSource+` ORDER BY i.id`)
	if err != nil {
		return nil, fmt.Errorf("list request integrations: %w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Integration, error) {
		var i Integration
		var imported bool
		var address string
		var config importedConfig
		if err := row.Scan(&i.ID, &i.Name, &i.Enabled, &i.InstallationID, &imported, &address, &config.installation, &config.key, &config.stored, &i.PluginConfig); err != nil {
			return i, err
		}
		if imported && i.Enabled {
			i.Enabled = config.apiKey(r.configs, address) != ""
		}
		return i, nil
	})
}

type ConfigDecoder interface {
	DecodeStoredConfig(installationID int, key string, stored []byte) (map[string]any, error)
}

type importedConfig struct {
	installation *int
	key          *string
	stored       []byte
}

func (c importedConfig) apiKey(configs ConfigDecoder, address string) string {
	if configs == nil || c.installation == nil || c.key == nil || strings.TrimSpace(address) == "" {
		return ""
	}
	value, err := configs.DecodeStoredConfig(*c.installation, *c.key, c.stored)
	if err != nil || value["url"] != address {
		return ""
	}
	apiKey, _ := value["api_key"].(string)
	if strings.TrimSpace(apiKey) == "" {
		return ""
	}
	return apiKey
}

type BorrowedServer struct {
	BaseURL  string
	APIKey   string `json:"-"`
	PluginID string
	Enabled  bool
	Revision int64
}

// GetIntegration reads the credential and its revision together. An imported
// connection can follow a key rotation, but never a move to another address
// or a replacement entry. Its former key is never a fallback.
func (r *Repository) GetIntegration(ctx context.Context, id string) (BorrowedServer, error) {
	var server BorrowedServer
	var imported bool
	var config importedConfig
	var updated *time.Time
	err := r.pool.QueryRow(ctx, `SELECT i.base_url, i.api_key_ref, coalesce(p.plugin_id, ''), i.enabled, i.revision,
		i.imported_config_id IS NOT NULL, cfg.plugin_installation_id, cfg.config_key, cfg.config_value, cfg.updated_at`+
		integrationSource+` WHERE i.id = $1`, id).Scan(&server.BaseURL, &server.APIKey, &server.PluginID, &server.Enabled, &server.Revision,
		&imported, &config.installation, &config.key, &config.stored, &updated)
	if errors.Is(err, pgx.ErrNoRows) {
		return BorrowedServer{}, ErrNotFound
	}
	if err != nil {
		return BorrowedServer{}, fmt.Errorf("get request integration: %w", err)
	}
	if !imported {
		server.APIKey, err = r.cipher.DecryptIfEncrypted(server.APIKey, apiKeyAAD(id))
		if err != nil {
			return BorrowedServer{}, fmt.Errorf("decrypt request integration %s api key: %w", id, err)
		}
		return server, nil
	}
	server.APIKey = config.apiKey(r.configs, server.BaseURL)
	if server.APIKey == "" || updated == nil {
		return BorrowedServer{}, ErrNotFound
	}
	server.Revision = updated.UnixMicro()
	return server, nil
}

func (r *Repository) scanIntegration(row pgx.Row) (Integration, error) {
	var i Integration
	if err := row.Scan(
		&i.ID, &i.Name, &i.Enabled, &i.BaseURL, &i.APIKeyRef,
		&i.UpdatedAt, &i.CapabilityID, &i.InstallationID, &i.SupportedMediaTypes, &i.PluginConfig, &i.Revision,
	); err != nil {
		return Integration{}, err
	}
	// Decrypt the stored api key (read-path contract: legacy plaintext passes
	// through, enc:v1: values decrypt, corrupt ciphertext errors). Callers
	// receive the literal key — there is no longer a ref/literal ambiguity.
	apiKey, err := r.cipher.DecryptIfEncrypted(i.APIKeyRef, apiKeyAAD(i.ID))
	if err != nil {
		return Integration{}, fmt.Errorf("decrypt request integration %s api key: %w", i.ID, err)
	}
	i.APIKeyRef = apiKey
	return i, nil
}
