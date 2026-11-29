package webhooksync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

const (
	defaultWebhookEventLogLimit = 50
	maxWebhookEventLogLimit     = 200
	webhookEventLogRetention    = 200
)

func (r *Repository) CreateEventLog(ctx context.Context, entry WebhookEventLog) (*WebhookEventLog, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin create webhook event log: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	attrsJSON, err := json.Marshal(postgresTextAttrs(entry.Attrs))
	if err != nil {
		return nil, fmt.Errorf("marshal webhook event log attrs: %w", err)
	}

	row := tx.QueryRow(ctx, `
		INSERT INTO webhook_sync_event_logs (
			connection_id, request_id, http_status, outcome, summary, error_message, body_excerpt, attrs
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8::jsonb)
		RETURNING id, connection_id, received_at, COALESCE(request_id, ''), http_status, outcome,
		          summary, COALESCE(error_message, ''), COALESCE(body_excerpt, ''), attrs`,
		entry.ConnectionID,
		postgresText(entry.RequestID),
		entry.HTTPStatus,
		entry.Outcome,
		postgresText(entry.Summary),
		postgresText(entry.ErrorMessage),
		postgresText(entry.BodyExcerpt),
		string(attrsJSON),
	)

	created, err := scanWebhookEventLog(row)
	if err != nil {
		return nil, err
	}

	if _, err := tx.Exec(ctx, `
		DELETE FROM webhook_sync_event_logs
		WHERE connection_id = $1
		  AND id NOT IN (
		    SELECT id
		    FROM webhook_sync_event_logs
		    WHERE connection_id = $1
		    ORDER BY received_at DESC, id DESC
		    LIMIT $2
		  )`,
		entry.ConnectionID,
		webhookEventLogRetention,
	); err != nil {
		return nil, fmt.Errorf("trim webhook event logs: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit create webhook event log: %w", err)
	}
	return created, nil
}

// postgresText swaps NUL bytes and invalid UTF-8 for U+FFFD, as
// logstream.SafeText does. Postgres text and jsonb columns refuse both, and
// a delivery body, a field parsed from it, or a provider's error text (a
// Plex error body cut at its size limit, say) may carry either. The delivery
// would then have no log row at all, and the connection's last error would
// keep its old value (#5518).
func postgresText(s string) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	return strings.ReplaceAll(s, "\x00", "\uFFFD")
}

// postgresTextAttrs applies postgresText to the keys and string values of an
// attrs map.
func postgresTextAttrs(attrs map[string]any) map[string]any {
	if attrs == nil {
		return nil
	}
	out := make(map[string]any, len(attrs))
	for key, value := range attrs {
		if text, ok := value.(string); ok {
			value = postgresText(text)
		}
		out[postgresText(key)] = value
	}
	return out
}

func scanWebhookEventLog(row interface {
	Scan(dest ...any) error
}) (*WebhookEventLog, error) {
	var entry WebhookEventLog
	var attrsJSON []byte
	if err := row.Scan(
		&entry.ID,
		&entry.ConnectionID,
		&entry.ReceivedAt,
		&entry.RequestID,
		&entry.HTTPStatus,
		&entry.Outcome,
		&entry.Summary,
		&entry.ErrorMessage,
		&entry.BodyExcerpt,
		&attrsJSON,
	); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrConnectionNotFound
		}
		return nil, fmt.Errorf("scan webhook event log: %w", err)
	}
	if len(attrsJSON) > 0 {
		if err := json.Unmarshal(attrsJSON, &entry.Attrs); err != nil {
			return nil, fmt.Errorf("decode webhook event log attrs: %w", err)
		}
	}
	return &entry, nil
}
