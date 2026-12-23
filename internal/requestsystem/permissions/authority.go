package permissions

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/requests"
)

// ReadAuthority reads what an account may use of every request system's
// permissions, and what its household narrowed for each profile, whether or
// not a plugin declares them now. The account may be one that does not exist
// yet, with ID 0. A database older than these settings has none.
func ReadAuthority(ctx context.Context, tx pgx.Tx, user *models.User) (Policy, map[string]Narrowing, error) {
	var present bool
	if err := tx.QueryRow(ctx, `SELECT to_regclass('public.request_permission_settings') IS NOT NULL`).Scan(&present); err != nil {
		return Policy{}, nil, fmt.Errorf("looking for request permission settings: %w", err)
	}
	var rows []row
	var own, group struct{ approval, limit string }
	if present {
		var stored []byte
		if err := tx.QueryRow(ctx, `
			SELECT coalesce(jsonb_agg(jsonb_build_object(`+settingColumns+`)), '[]')
			FROM request_permission_scopes sc JOIN request_permission_settings st ON st.scope_id = sc.id
			WHERE sc.user_id = $1 OR sc.user_id IS NULL AND (sc.group_id IS NULL OR sc.group_id = $2)`,
			user.ID, user.AccessGroupID).Scan(&stored); err != nil {
			return Policy{}, nil, fmt.Errorf("reading request permission settings: %w", err)
		}
		if err := json.Unmarshal(stored, &rows); err != nil {
			return Policy{}, nil, fmt.Errorf("reading request permission settings: %w", err)
		}
		if err := tx.QueryRow(ctx, `
			SELECT coalesce(ul.approval_mode, ''), coalesce(ul.limit_mode, ''), coalesce(gl.approval_mode, ''), coalesce(gl.limit_mode, '')
			FROM (SELECT) one
			LEFT JOIN request_user_limits ul ON ul.user_id = $1
			LEFT JOIN request_group_limits gl ON gl.group_id = $2 AND $3`, user.ID, user.AccessGroupID, access.GroupApplies(user)).
			Scan(&own.approval, &own.limit, &group.approval, &group.limit); err != nil {
			return Policy{}, nil, fmt.Errorf("reading request limits: %w", err)
		}
	}
	policy, profiles := divide(rows, user.Role == models.RoleAdmin, access.GroupApplies(user))
	policy.group = speaksOf(requests.ApprovalMode(group.approval), requests.LimitMode(group.limit))
	policy.account = speaksOf(requests.ApprovalMode(own.approval), requests.LimitMode(own.limit))
	return policy, profiles, nil
}
