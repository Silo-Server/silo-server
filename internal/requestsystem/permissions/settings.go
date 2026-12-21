package permissions

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"

	contract "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/requestsystem"

	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/requests"
	"github.com/Silo-Server/silo-server/internal/requestsystem"
)

// AnyRevision saves over whatever is stored.
const AnyRevision int64 = -1

// MaxWindowDays is the longest window a limit here can have.
const MaxWindowDays = 3650

// Scope is whom settings are for. The zero value is the server; otherwise it
// names an access group, an account, or a profile with its account.
type Scope struct {
	GroupID   int64
	AccountID int
	ProfileID string
}

// Settings are what one scope says about the shared permissions and those of
// one plugin.
type Settings struct {
	// Revision changes with every save of the scope; 0 is nothing saved yet.
	Revision int64
	Settings []Setting
}

// Settings returns a scope's settings, or requests.ErrNotFound for a request
// system, group, account or profile that does not exist. Settings of a
// permission the plugin no longer declares are included.
func (s *Store) Settings(ctx context.Context, owner requestsystem.Owner, scope Scope) (*Settings, error) {
	if _, err := s.Catalog(ctx, owner); err != nil {
		return nil, err
	}
	var exists bool
	if err := s.pool.QueryRow(ctx, `SELECT CASE
		WHEN $1::bigint <> 0 THEN EXISTS (SELECT 1 FROM access_groups WHERE id = $1)
		WHEN $3 <> '' THEN EXISTS (SELECT 1 FROM user_profiles WHERE user_id = $2 AND id = $3)
		WHEN $2::int <> 0 THEN EXISTS (SELECT 1 FROM users WHERE id = $2)
		ELSE true END`, scope.GroupID, scope.AccountID, scope.ProfileID).Scan(&exists); err != nil {
		return nil, fmt.Errorf("reading request permission settings: %w", err)
	}
	if !exists {
		return nil, requests.ErrNotFound
	}
	return readSettings(ctx, s.pool, owner.PluginID, scope)
}

func readSettings(ctx context.Context, db querier, pluginID string, scope Scope) (*Settings, error) {
	rows, err := db.Query(ctx, `
		SELECT sc.revision, st.permission, st.media_type, st.level, st.limit_mode, st.max_requests, st.window_days
		FROM request_permission_scopes sc
		LEFT JOIN request_permission_settings st ON st.scope_id = sc.id AND st.plugin_id IN ('', $4)
		WHERE sc.group_id IS NOT DISTINCT FROM nullif($1::bigint, 0) AND sc.user_id IS NOT DISTINCT FROM nullif($2::int, 0)
		  AND sc.profile_id IS NOT DISTINCT FROM nullif($3, '')
		ORDER BY st.plugin_id, st.permission, st.media_type`, scope.GroupID, scope.AccountID, scope.ProfileID, pluginID)
	if err != nil {
		return nil, fmt.Errorf("reading request permission settings: %w", err)
	}
	defer rows.Close()
	out := &Settings{Settings: []Setting{}}
	for rows.Next() {
		var permission, mediaType, level, limitMode *string
		var one Setting
		if err := rows.Scan(&out.Revision, &permission, &mediaType, &level, &limitMode, &one.MaxRequests, &one.WindowDays); err != nil {
			return nil, fmt.Errorf("reading request permission settings: %w", err)
		}
		if permission != nil {
			one.Permission, one.MediaType, one.Level, one.LimitMode = *permission, *mediaType, Level(*level), requests.LimitMode(*limitMode)
			out.Settings = append(out.Settings, one)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading request permission settings: %w", err)
	}
	return out, nil
}

// ReplaceSettings saves what a scope says about the shared permissions and
// those of the owner's plugin, when the scope is still at revision
// (AnyRevision to save over it). Settings of other plugins stay. manager is
// the household's main profile when it makes the change, and the zero value
// for an administrator; the change is refused with
// auth.ErrActingProfileChanged when that profile's PIN or standing changed.
func (s *Store) ReplaceSettings(ctx context.Context, owner requestsystem.Owner, scope Scope, settings []Setting, revision int64, manager auth.ActingProfile) (*Settings, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return nil, fmt.Errorf("saving request permission settings: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	id, current, before, err := s.beginReplace(ctx, tx, owner, scope, manager)
	if err != nil {
		return nil, err
	}
	if revision != AnyRevision && revision != current {
		return nil, requests.ErrStaleRevision
	}
	catalog, err := readCatalog(ctx, tx, owner, "")
	if err != nil {
		return nil, err
	}
	if err := checkSettings(catalog, scope, before.Settings, settings); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM request_permission_settings WHERE scope_id = $1 AND plugin_id IN ('', $2)`, id, owner.PluginID); err != nil {
		return nil, fmt.Errorf("saving request permission settings: %w", err)
	}
	if err := insertSettings(ctx, tx, id, owner.PluginID, settings, ""); err != nil {
		return nil, err
	}
	if _, err := touchScope(ctx, tx, id); err != nil {
		return nil, err
	}
	after, err := readSettings(ctx, tx, owner.PluginID, scope)
	if err != nil {
		return nil, err
	}
	var audit *auditmutation.Entry
	if scope.ProfileID != "" {
		// As every other change to what a profile may do.
		if audit, err = auditmutation.RecordMutation(ctx, tx, auditmutation.ActionProfileUpdated, auditmutation.TargetProfile, scope.ProfileID, 200,
			auditmutation.Changes(auditValues(before.Settings), auditValues(after.Settings))); err != nil {
			return nil, fmt.Errorf("recording changed request permissions: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("saving request permission settings: %w", err)
	}
	auditmutation.CommitMutation(ctx, audit)
	return after, nil
}

// beginReplace locks the scope's owner and then the scope, and returns its
// row, the revision it had and its settings.
func (s *Store) beginReplace(ctx context.Context, tx pgx.Tx, owner requestsystem.Owner, scope Scope, manager auth.ActingProfile) (int64, int64, *Settings, error) {
	if scope.ProfileID != "" {
		if err := auditmutation.LockAccountWithActors(ctx, tx, scope.AccountID, auditmutation.AccountKeyShare); err != nil {
			return 0, 0, nil, err
		}
	}
	if manager.ID != "" {
		// Never waits: a profile write holds this row and may then need the
		// account. A row being written counts as changed.
		var same bool
		err := tx.QueryRow(ctx, `SELECT coalesce((SELECT pin_revision = $3 AND is_primary FROM user_profiles
			WHERE user_id = $1 AND id = $2 FOR SHARE SKIP LOCKED), false)`, scope.AccountID, manager.ID, manager.PINRevision).Scan(&same)
		if err != nil {
			return 0, 0, nil, fmt.Errorf("checking the acting profile: %w", err)
		}
		if !same {
			return 0, 0, nil, auth.ErrActingProfileChanged
		}
	}
	id, revision, exists, err := lockScope(ctx, tx, scope)
	if err != nil {
		return 0, 0, nil, err
	}
	if !exists {
		return 0, 0, nil, requests.ErrNotFound
	}
	before, err := readSettings(ctx, tx, owner.PluginID, scope)
	return id, revision, before, err
}

// lockScope locks the scope's row, creating it when there is none, and
// returns the revision it had: 0 for a new one. exists is false when the
// group, account or profile is gone.
func lockScope(ctx context.Context, tx pgx.Tx, scope Scope) (id, revision int64, exists bool, err error) {
	parent, args := "", []any{}
	switch {
	case scope.GroupID != 0:
		parent, args = `SELECT 1 FROM access_groups WHERE id = $1 FOR KEY SHARE`, []any{scope.GroupID}
	case scope.ProfileID != "":
		parent, args = `SELECT 1 FROM user_profiles WHERE user_id = $1 AND id = $2 FOR KEY SHARE`, []any{scope.AccountID, scope.ProfileID}
	case scope.AccountID != 0:
		parent, args = `SELECT 1 FROM users WHERE id = $1 FOR KEY SHARE`, []any{scope.AccountID}
	}
	if parent != "" {
		tag, err := tx.Exec(ctx, parent, args...)
		if err != nil {
			return 0, 0, false, fmt.Errorf("locking request permission settings: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return 0, 0, false, nil
		}
	}
	err = tx.QueryRow(ctx, `
		INSERT INTO request_permission_scopes (group_id, user_id, profile_id)
		VALUES (nullif($1::bigint, 0), nullif($2::int, 0), nullif($3, ''))
		ON CONFLICT ON CONSTRAINT request_permission_scopes_key DO NOTHING RETURNING id`,
		scope.GroupID, scope.AccountID, scope.ProfileID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		err = tx.QueryRow(ctx, `
			SELECT id, revision FROM request_permission_scopes
			WHERE group_id IS NOT DISTINCT FROM nullif($1::bigint, 0) AND user_id IS NOT DISTINCT FROM nullif($2::int, 0)
			  AND profile_id IS NOT DISTINCT FROM nullif($3, '') FOR UPDATE`,
			scope.GroupID, scope.AccountID, scope.ProfileID).Scan(&id, &revision)
	}
	if err != nil {
		return 0, 0, false, fmt.Errorf("locking request permission settings: %w", err)
	}
	return id, revision, true, nil
}

// touchScope gives the scope a new revision.
func touchScope(ctx context.Context, tx pgx.Tx, id int64) (int64, error) {
	var revision int64
	if err := tx.QueryRow(ctx, `UPDATE request_permission_scopes SET updated_at = now() WHERE id = $1 RETURNING revision`, id).Scan(&revision); err != nil {
		return 0, fmt.Errorf("saving request permission settings: %w", err)
	}
	return revision, nil
}

func insertSettings(ctx context.Context, tx pgx.Tx, scopeID int64, pluginID string, settings []Setting, onConflict string) error {
	for _, one := range settings {
		if _, err := tx.Exec(ctx, `
			INSERT INTO request_permission_settings (scope_id, plugin_id, permission, media_type, level, limit_mode, max_requests, window_days)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8) `+onConflict,
			scopeID, pluginOf(pluginID, one.Permission), one.Permission, one.MediaType, one.Level, one.LimitMode, one.MaxRequests, one.WindowDays); err != nil {
			return fmt.Errorf("saving a request permission setting: %w", err)
		}
	}
	return nil
}

// checkSettings refuses settings the scope cannot have, naming each field.
// before are the scope's stored settings: one for a permission the plugin
// stopped declaring can stay.
func checkSettings(catalog *Catalog, scope Scope, before, settings []Setting) error {
	problems := map[string]string{}
	seen := map[key]bool{}
	for i, one := range settings {
		refuse := func(field, why string) { problems[fmt.Sprintf("settings[%d].%s", i, field)] = why }
		k := key{permission: one.Permission, mediaType: one.MediaType}
		known := func(have []Setting) bool {
			return slices.ContainsFunc(have, func(s Setting) bool { return s.Permission == one.Permission && s.MediaType == one.MediaType })
		}
		declared := slices.ContainsFunc(catalog.Permissions, func(d Declared) bool {
			return d.Key == one.Permission && slices.Contains(d.MediaTypes, one.MediaType)
		})
		switch {
		case one.Permission == contract.PermissionRequest:
			refuse("permission", "Who may request is set by the request settings and limits.")
			continue
		case !declared && !known(before):
			refuse("permission", "The request system has no such permission for this media type.")
			continue
		case seen[k]:
			refuse("permission", "A permission has one setting for each media type.")
			continue
		}
		seen[k] = true

		levels, limits := []Level{LevelInherit, LevelOff, LevelApproval, LevelAllowed}, []requests.LimitMode{requests.LimitModeInherit, requests.LimitModeCustom, requests.LimitModeUnlimited}
		switch {
		case scope == Scope{}:
			// Nothing is above the server to inherit from.
			levels, limits = levels[1:], limits[1:]
		case scope.ProfileID != "":
			// A profile can only narrow.
			levels, limits = levels[:3], limits[:2]
		}
		if one.Permission == contract.PermissionApprove {
			if scope.ProfileID != "" && !Narrowable(one.Permission) {
				refuse("permission", "Only an account can be allowed to approve requests.")
				continue
			}
			levels = slices.DeleteFunc(levels, func(l Level) bool { return l == LevelApproval })
			limits = []requests.LimitMode{requests.LimitModeInherit}
		}
		if !slices.Contains(levels, one.Level) {
			refuse("level", "This level can't be set here.")
		}
		if !slices.Contains(limits, one.LimitMode) {
			refuse("limit_mode", "This limit can't be set here.")
		}
		custom := one.LimitMode == requests.LimitModeCustom
		if custom && (one.MaxRequests == nil || *one.MaxRequests < 0) || !custom && one.MaxRequests != nil {
			refuse("max_requests", "A custom limit, and no other, needs a number of requests (0 or more).")
		}
		if custom && (one.WindowDays == nil || *one.WindowDays < 1 || *one.WindowDays > MaxWindowDays) || !custom && one.WindowDays != nil {
			refuse("window_days", fmt.Sprintf("A custom limit, and no other, needs a window of 1 to %d days.", MaxWindowDays))
		}
	}
	if len(problems) > 0 {
		return &requests.ValidationError{FieldErrors: problems}
	}
	return nil
}

// Narrowable reports whether a household can narrow the permission for a
// profile. request.approve reaches the main profile alone, and "request" is
// narrowed by the profile's request block.
func Narrowable(permission string) bool {
	return permission != contract.PermissionApprove && permission != contract.PermissionRequest
}

func auditValues(settings []Setting) map[string]any {
	out := map[string]any{}
	for _, one := range settings {
		value := map[string]any{"level": one.Level, "limit_mode": one.LimitMode}
		if limit := one.limit(); limit != nil {
			value["max_requests"], value["window_days"] = limit.Requests, limit.Days
		}
		out["request_permissions."+one.Permission+"."+one.MediaType] = value
	}
	return out
}
