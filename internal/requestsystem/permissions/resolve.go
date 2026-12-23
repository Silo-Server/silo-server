package permissions

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/requests"
	"github.com/Silo-Server/silo-server/internal/requestsystem"
)

// maxWindowDays keeps a window inside what PostgreSQL can subtract from now.
// The built-in limits accept any number of days.
const maxWindowDays = 36500

// Store keeps the permission settings and answers what a person may do. It
// is the requestsystem.GrantResolver of a server.
type Store struct {
	pool *pgxpool.Pool
}

var _ requestsystem.GrantResolver = (*Store)(nil)

func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// querier is a pool or a transaction.
type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// person is everything that decides what one profile may do.
type person struct {
	requestsystem.Person
	primary bool
	admin   bool
	enabled bool
	// blocked is the account or the profile kept from requests, and closed
	// requests turned off for the server.
	blocked  bool
	closed   bool
	request  requests.EffectivePolicy
	group    *requests.GroupLimit
	own      *requests.UserLimit
	policy   Policy
	narrowed Narrowing
	declared []Declared
	// types are the media types the request system takes or ever took.
	types []string
}

// holding is one permission a person holds, with its limits as they were set.
type holding struct {
	level   Level
	account *requestsystem.Limit
	profile *requestsystem.Limit
	// shared says the account limit is the one of the request settings, which
	// counts every media type without a limit of its own together.
	shared bool
}

const settingColumns = `'plugin_id', st.plugin_id, 'permission', st.permission, 'media_type', st.media_type,
	'level', st.level, 'limit_mode', st.limit_mode, 'max_requests', st.max_requests, 'window_days', st.window_days,
	'profile_id', coalesce(sc.profile_id, ''),
	'scope', CASE WHEN sc.group_id IS NOT NULL THEN 'group' WHEN sc.profile_id IS NOT NULL THEN 'profile'
		WHEN sc.user_id IS NOT NULL THEN 'account' ELSE 'server' END`

// scopeApplies is, over a scope sc, one that says something about the account
// u and its profile p.
const scopeApplies = `(sc.user_id = u.id AND (sc.profile_id IS NULL OR sc.profile_id = p.id)
	OR sc.user_id IS NULL AND (sc.group_id IS NULL OR sc.group_id = u.access_group_id))`

// readPeople reads everyone where selects in one statement, so settings that
// change at the same time are seen before or after the change and never half
// of it. where can use the account u, its profile p, and arguments from $3.
func readPeople(ctx context.Context, db querier, owner requestsystem.Owner, where string, args ...any) ([]*person, error) {
	rows, err := db.Query(ctx, `
		SELECT u.id, p.id, u.role, u.enabled, u.requests_allowed, u.access_group_id, g.requests_allowed, p.is_primary, p.requests_blocked,
			coalesce(s.requests_enabled, false), coalesce(s.global_max_requests, 5), coalesce(s.global_window_days, 7),
			coalesce(s.global_auto_approval_enabled, false),
			ul.limit_mode, ul.max_requests, ul.window_days, ul.approval_mode,
			gl.limit_mode, gl.max_requests, gl.window_days, gl.approval_mode,
			coalesce((SELECT jsonb_build_object('permissions', sy.permissions, 'names', sy.media_type_names) FROM request_permission_systems sy
				WHERE sy.plugin_id = $1 AND sy.capability_id = $2), '{}'),
			coalesce((SELECT jsonb_agg(jsonb_build_object(`+settingColumns+`))
				FROM request_permission_scopes sc JOIN request_permission_settings st ON st.scope_id = sc.id
				WHERE st.plugin_id IN ('', $1) AND `+scopeApplies+`), '[]')
		FROM users u
		JOIN user_profiles p ON p.user_id = u.id
		LEFT JOIN access_groups g ON g.id = u.access_group_id
		LEFT JOIN request_settings s ON s.id
		LEFT JOIN request_user_limits ul ON ul.user_id = u.id
		LEFT JOIN request_group_limits gl ON gl.group_id = u.access_group_id
		WHERE `+where+`
		ORDER BY u.id, p.id`, append([]any{owner.PluginID, owner.CapabilityID}, args...)...)
	if err != nil {
		return nil, fmt.Errorf("reading request permissions: %w", err)
	}
	people, err := pgx.CollectRows(rows, scanPerson)
	if err != nil {
		return nil, fmt.Errorf("reading request permissions: %w", err)
	}
	return people, nil
}

// readPerson returns nil for a person who does not exist.
func readPerson(ctx context.Context, db querier, owner requestsystem.Owner, who requestsystem.Person) (*person, error) {
	people, err := readPeople(ctx, db, owner, `u.id = $3 AND p.id = $4`, who.AccountID, who.ProfileID)
	if err != nil || len(people) == 0 {
		return nil, err
	}
	return people[0], nil
}

func scanPerson(line pgx.CollectableRow) (*person, error) {
	var out person
	var user models.User
	var groupAllows *bool
	var settings requests.Settings
	var own, group struct {
		limit, approval *string
		max, days       *int
	}
	var declared, stored []byte
	if err := line.Scan(&out.AccountID, &out.ProfileID, &user.Role, &out.enabled, &user.RequestsAllowed, &user.AccessGroupID, &groupAllows, &out.primary, &out.blocked,
		&settings.RequestsEnabled, &settings.GlobalMaxRequests, &settings.GlobalWindowDays, &settings.GlobalAutoApprovalEnabled,
		&own.limit, &own.max, &own.days, &own.approval, &group.limit, &group.max, &group.days, &group.approval,
		&declared, &stored); err != nil {
		return nil, err
	}

	out.admin = user.Role == models.RoleAdmin
	grouped := access.GroupApplies(&user) && groupAllows != nil
	var groupPolicy *access.GroupPolicy
	if grouped {
		groupPolicy = &access.GroupPolicy{RequestsAllowed: *groupAllows}
	}
	if own.limit != nil {
		out.own = &requests.UserLimit{LimitMode: requests.LimitMode(*own.limit), MaxRequests: own.max, WindowDays: own.days,
			ApprovalMode: requests.ApprovalMode(*own.approval)}
	}
	if grouped && group.limit != nil {
		out.group = &requests.GroupLimit{LimitMode: requests.LimitMode(*group.limit), MaxRequests: group.max, WindowDays: group.days,
			ApprovalMode: requests.ApprovalMode(*group.approval)}
	}
	allowed := access.ApplyGroupPolicy(&user, groupPolicy).RequestsAllowed
	out.request = requests.LayeredPolicy(settings, allowed, out.group, out.own, out.admin)
	out.blocked, out.closed = out.blocked || out.request.Blocked, !out.request.RequestsEnabled

	var rows []row
	if err := json.Unmarshal(stored, &rows); err != nil {
		return nil, fmt.Errorf("reading request permission settings: %w", err)
	}
	var system struct {
		Permissions []Declared        `json:"permissions"`
		Names       map[string]string `json:"names"`
	}
	if err := json.Unmarshal(declared, &system); err != nil {
		return nil, fmt.Errorf("reading declared request permissions: %w", err)
	}
	out.declared, out.types = system.Permissions, knownTypes(system.Names)
	policy, profiles := divide(rows, out.admin, grouped)
	out.policy, out.narrowed = policy, profiles[out.ProfileID]
	return &out, nil
}

// holdings returns what the person holds for one media type; nothing once
// their account is disabled, so what they still have waiting never starts.
func (p *person) holdings(pluginID, mediaType string) map[string]holding {
	held := map[string]holding{}
	if !p.enabled {
		return held
	}
	approve := p.policy.allowance(Key{"", requestsystem.PermissionApprove, mediaType}, p.primary)
	// A block is about asking. An administrator keeps the queue through one,
	// and while requests are off.
	if approve.level == LevelAllowed && (p.admin || !p.blocked && !p.closed) {
		held[requestsystem.PermissionApprove] = holding{level: LevelAllowed}
	}
	if p.blocked || p.closed {
		return held
	}
	if request := p.requesting(mediaType); request.level.rank() > 0 {
		held[requestsystem.PermissionRequest] = request
	}
	for _, declared := range p.declared {
		if !slices.Contains(declared.MediaTypes, mediaType) {
			continue
		}
		k := Key{pluginOf(pluginID, declared.Key), declared.Key, mediaType}
		base, own := p.policy.allowance(k, p.primary), p.narrowed[k]
		out := holding{level: base.level, account: base.limit}
		if own.Level.set() && own.Level.rank() < out.level.rank() {
			out.level = own.Level
		}
		if !p.admin || !p.primary {
			out.profile = own.limit()
		}
		if out.level.rank() > 0 {
			held[declared.Key] = out
		}
	}
	return held
}

// requesting is the "request" permission for one media type: the request
// settings and limits, except where a setting for the type says otherwise. The
// nearer scope wins, so an account's own limit is not cut by what the server
// says about a type, and within a scope the type's setting wins.
func (p *person) requesting(mediaType string) holding {
	out := holding{level: LevelApproval, shared: true}
	if p.request.AutoApprove {
		out.level = LevelAllowed
	}
	if !p.request.Unlimited {
		out.account = &requestsystem.Limit{Requests: p.request.MaxRequests, Days: min(p.request.WindowDays, maxWindowDays)}
	}
	set := p.policy.layers[Key{"", requestsystem.PermissionRequest, mediaType}]
	if p.admin && p.primary {
		// As for every other permission, only a setting of the account itself
		// holds an administrator back.
		set.server, set.group = Setting{}, Setting{}
	}
	layers := []struct {
		approval requests.ApprovalMode
		limit    requests.LimitMode
		own      Setting
	}{{own: set.server}, {own: set.group}, {own: set.account}}
	if p.group != nil {
		layers[1].approval, layers[1].limit = p.group.ApprovalMode, p.group.LimitMode
	}
	if p.own != nil {
		layers[2].approval, layers[2].limit = p.own.ApprovalMode, p.own.LimitMode
	}
	var said Setting // what the settings for the type come to
	for _, layer := range layers {
		// The limits of a nearer scope speak for every type.
		if layer.approval != "" && layer.approval != requests.ApprovalModeInherit {
			said.Level = LevelInherit
		}
		if layer.limit != "" && layer.limit != requests.LimitModeInherit {
			said.LimitMode = requests.LimitModeInherit
		}
		if layer.own.Level.set() {
			said.Level = layer.own.Level
		}
		if layer.own.setsLimit() {
			said.LimitMode, said.MaxRequests, said.WindowDays = layer.own.LimitMode, layer.own.MaxRequests, layer.own.WindowDays
		}
	}
	if said.Level.set() {
		out.level = said.Level
	}
	if said.setsLimit() && !p.admin {
		out.account, out.shared = said.limit(), false
	}
	return out
}

// apart are the media types the shared request limit does not count.
func (p *person) apart() []string {
	out := []string{}
	for _, mediaType := range p.types {
		if !p.requesting(mediaType).shared {
			out = append(out, mediaType)
		}
	}
	return out
}

// ResolveGrants implements requestsystem.GrantResolver.
func (s *Store) ResolveGrants(ctx context.Context, tx pgx.Tx, owner requestsystem.Owner, who requestsystem.Person, mediaType string) (map[string]requestsystem.Grant, error) {
	p, err := readPerson(ctx, tx, owner, who)
	if err != nil || p == nil {
		return nil, err
	}
	grants := map[string]requestsystem.Grant{}
	for permission, held := range p.holdings(owner.PluginID, mediaType) {
		grant := requestsystem.Grant{Level: protoLevel(held.level), AccountLimit: held.account, ProfileLimit: held.profile}
		if held.shared && held.account != nil {
			// A commit counts one media type. What the others used comes off
			// here, under the account lock the commit already holds.
			other, err := countUsed(ctx, tx, owner, who.AccountID, "", permission, "", append(p.apart(), mediaType), held.account.Days)
			if err != nil {
				return nil, err
			}
			grant.AccountLimit = &requestsystem.Limit{Requests: max(0, held.account.Requests-other), Days: held.account.Days}
		}
		grants[permission] = grant
	}
	return grants, nil
}

// Approvers returns everyone who may approve requests of this media type now,
// as ResolveGrants would answer for each of them: the main profile of each
// account that holds request.approve.
func (s *Store) Approvers(ctx context.Context, owner requestsystem.Owner, mediaType string) ([]requestsystem.Person, error) {
	// Only people who may hold it; holdings decides. Starting from the few
	// settings that allow it keeps this quick with many accounts.
	people, err := readPeople(ctx, s.pool, owner, `u.enabled AND p.is_primary AND (u.role = $3 OR NOT p.requests_blocked) AND u.id IN (
		WITH allows AS (
			SELECT sc.group_id, sc.user_id FROM request_permission_scopes sc JOIN request_permission_settings st ON st.scope_id = sc.id
			WHERE st.permission = $4 AND st.media_type = $5 AND st.level = 'allowed'
		)
		SELECT id FROM users WHERE role = $3 OR EXISTS (SELECT 1 FROM allows WHERE group_id IS NULL AND user_id IS NULL)
		UNION SELECT user_id FROM allows WHERE user_id IS NOT NULL
		UNION SELECT m.id FROM users m JOIN allows ON allows.group_id = m.access_group_id)`,
		models.RoleAdmin, requestsystem.PermissionApprove, mediaType)
	if err != nil {
		return nil, err
	}
	var out []requestsystem.Person
	for _, one := range people {
		if _, holds := one.holdings(owner.PluginID, mediaType)[requestsystem.PermissionApprove]; holds {
			out = append(out, one.Person)
		}
	}
	return out, nil
}

// countUsed counts what the account, or one profile of it, used of a
// permission in the window: for mediaType, or with "" for every type but
// those in except. It has to count as requestsystem.Store.Commit does.
func countUsed(ctx context.Context, db querier, owner requestsystem.Owner, account int, profile, permission, mediaType string, except []string, days int) (int, error) {
	var used int
	if err := db.QueryRow(ctx, `
		SELECT count(*) FROM request_system_usage
		WHERE user_id = $1 AND plugin_id = $2 AND capability_id = $3 AND permission = $4
		  AND ($5 = '' OR media_type = $5) AND media_type <> ALL(coalesce($6::text[], '{}'))
		  AND used_at > now() - make_interval(days => $7) AND ($8 = '' OR profile_id = $8)`,
		account, owner.PluginID, owner.CapabilityID, permission, mediaType, except, days, profile).Scan(&used); err != nil {
		return 0, fmt.Errorf("counting requests: %w", err)
	}
	return used, nil
}

// RequestsUsed counts what an account used of its request limit in the last
// days: every media type together, without those that have a limit of their own.
func (s *Store) RequestsUsed(ctx context.Context, owner requestsystem.Owner, account, days int) (int, error) {
	people, err := readPeople(ctx, s.pool, owner, `u.id = $3 AND p.is_primary`, account)
	if err != nil {
		return 0, err
	}
	var except []string
	if len(people) > 0 {
		except = people[0].apart()
	}
	return countUsed(ctx, s.pool, owner, account, "", requestsystem.PermissionRequest, "", except, min(days, maxWindowDays))
}

// Usage is a limit and what is left of it.
type Usage struct {
	requestsystem.Limit
	Remaining int
}

// Held is one permission a person holds now for one media type.
type Held struct {
	Permission string
	MediaType  string
	Level      Level
	// AccountLimit is shared by every profile of the account, ProfileLimit is
	// the profile's own. Both apply; nil is no limit.
	AccountLimit *Usage
	ProfileLimit *Usage
}

// Effective returns what a person holds, movies first, then series and then any
// other type, with what is left of each limit. It is what a commit made now would enforce. A
// person who does not exist holds nothing.
func (s *Store) Effective(ctx context.Context, owner requestsystem.Owner, who requestsystem.Person) ([]Held, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, fmt.Errorf("reading request permissions: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	p, err := readPerson(ctx, tx, owner, who)
	if err != nil || p == nil {
		return nil, err
	}
	order := []string{requestsystem.PermissionRequest, requestsystem.PermissionApprove}
	for _, declared := range p.declared {
		order = append(order, declared.Key)
	}
	var out []Held
	for _, mediaType := range p.types {
		holdings := p.holdings(owner.PluginID, mediaType)
		for _, permission := range order {
			held, ok := holdings[permission]
			if !ok {
				continue
			}
			usage := func(limit *requestsystem.Limit, profile string) (*Usage, error) {
				if limit == nil {
					return nil, nil
				}
				counted, except := mediaType, []string(nil)
				if held.shared {
					counted, except = "", p.apart()
				}
				used, err := countUsed(ctx, tx, owner, who.AccountID, profile, permission, counted, except, limit.Days)
				return &Usage{Limit: *limit, Remaining: max(0, limit.Requests-used)}, err
			}
			one := Held{Permission: permission, MediaType: mediaType, Level: held.level}
			if one.AccountLimit, err = usage(held.account, ""); err != nil {
				return nil, err
			}
			if one.ProfileLimit, err = usage(held.profile, who.ProfileID); err != nil {
				return nil, err
			}
			out = append(out, one)
		}
	}
	return out, nil
}

// ViewerGrants renders what Effective returned for one media type as a
// plugin gets it in RequestViewer.grants.
func ViewerGrants(held []Held, mediaType string) []*pluginv1.RequestGrant {
	var out []*pluginv1.RequestGrant
	for _, one := range held {
		if one.MediaType != mediaType {
			continue
		}
		grant := &pluginv1.RequestGrant{Key: one.Permission, Level: protoLevel(one.Level)}
		for _, usage := range []*Usage{one.AccountLimit, one.ProfileLimit} {
			if usage != nil && (grant.Remaining == nil || int32(usage.Remaining) < *grant.Remaining) { //nolint:gosec // at most a stored integer
				grant.Remaining = new(int32(usage.Remaining)) //nolint:gosec // as above
			}
		}
		out = append(out, grant)
	}
	return out
}

func protoLevel(level Level) pluginv1.RequestPermissionLevel {
	switch level {
	case LevelAllowed:
		return pluginv1.RequestPermissionLevel_REQUEST_PERMISSION_LEVEL_ALLOWED
	case LevelApproval:
		return pluginv1.RequestPermissionLevel_REQUEST_PERMISSION_LEVEL_APPROVAL
	}
	return pluginv1.RequestPermissionLevel_REQUEST_PERMISSION_LEVEL_OFF
}
