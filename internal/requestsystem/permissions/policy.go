// Package permissions decides who may use the permissions of a
// request_system.v1 plugin. The plugin declares which permissions exist.
// Administrators say who has them, for the server, an access group or an
// account, and a household's main profile can narrow its profiles further.
//
// Three keys are Silo's own, and their settings belong to no plugin, so they
// survive a change of plugin. "request" follows the request settings, group
// and account limits and request blocks the built-in request system uses; a
// setting here is for one media type that differs from them. "request.approve"
// is always there, whatever a plugin declares. "request.4k" exists while the
// plugin declares it.
package permissions

import (
	"github.com/Silo-Server/silo-server/internal/requests"
	"github.com/Silo-Server/silo-server/internal/requestsystem"
)

// Level is how far a permission goes.
type Level string

const (
	LevelInherit  Level = "inherit"
	LevelOff      Level = "off"
	LevelApproval Level = "approval"
	LevelAllowed  Level = "allowed"
)

func (l Level) set() bool { return l != "" && l != LevelInherit }

// rank orders levels. Anything unknown is off.
func (l Level) rank() int {
	switch l {
	case LevelAllowed:
		return 2
	case LevelApproval:
		return 1
	}
	return 0
}

// Setting is what one scope says about one permission and media type.
type Setting struct {
	Permission string
	MediaType  string
	Level      Level
	LimitMode  requests.LimitMode // inherit, custom or unlimited
	// MaxRequests per WindowDays, for LimitModeCustom only.
	MaxRequests *int
	WindowDays  *int
}

func (s Setting) limit() *requestsystem.Limit {
	if s.LimitMode != requests.LimitModeCustom || s.MaxRequests == nil || s.WindowDays == nil {
		return nil
	}
	return &requestsystem.Limit{Requests: *s.MaxRequests, Days: *s.WindowDays}
}

// same reports whether two settings say the same. One that is not there
// inherits.
func (s Setting) same(other Setting) bool {
	mine, theirs := s.limit(), other.limit()
	return (s.Level == other.Level || !s.Level.set() && !other.Level.set()) && s.setsLimit() == other.setsLimit() &&
		(mine == nil) == (theirs == nil) && (mine == nil || *mine == *theirs)
}

// setsLimit reports whether the setting has a say about the limit.
func (s Setting) setsLimit() bool {
	return s.LimitMode == requests.LimitModeCustom || s.LimitMode == requests.LimitModeUnlimited
}

// Key names a permission for one media type. The plugin is empty for a
// shared permission.
type Key struct{ Plugin, Permission, MediaType string }

type scopeKind string

const (
	scopeServer  scopeKind = "server"
	scopeGroup   scopeKind = "group"
	scopeAccount scopeKind = "account"
	scopeProfile scopeKind = "profile"
)

// layers are the settings above the profile, nearest last.
type layers struct{ server, group, account Setting }

func (l layers) same(other layers) bool {
	return l.server.same(other.server) && l.group.same(other.group) && l.account.same(other.account)
}

// Policy is what the server, the access group and the account say about an
// account's permissions, before what a plugin declares and what a household
// narrows.
type Policy struct {
	admin  bool
	layers map[Key]layers
	// group and account say which of the two the request limits of each scope
	// set themselves. That overrules what a scope around it says of a media type.
	group, account speaks
}

// speaks says whether request limits set an approval and a limit.
type speaks struct{ approval, limit bool }

func speaksOf(approval requests.ApprovalMode, limit requests.LimitMode) speaks {
	return speaks{
		approval: approval != "" && approval != requests.ApprovalModeInherit,
		limit:    limit != "" && limit != requests.LimitModeInherit,
	}
}

// allowance is one permission after its layers. A nil limit is none.
type allowance struct {
	level Level
	limit *requestsystem.Limit
}

// allowance resolves one permission for the account's main profile or
// another one. A server administrator acts as one only through the main
// profile, as everywhere in Silo, so another profile of the account gets what
// the settings say. No limit caps an administrator's account, as with the
// built-in request limit.
func (p Policy) allowance(k Key, primary bool) allowance {
	set := p.layers[k]
	if p.admin && primary {
		if k.Permission != requestsystem.PermissionApprove && set.account.Level.set() {
			return allowance{level: set.account.Level}
		}
		return allowance{level: LevelAllowed}
	}
	out := allowance{level: LevelOff}
	for _, layer := range []Setting{set.server, set.group, set.account} {
		if layer.Level.set() {
			out.level = layer.Level
		}
		if layer.setsLimit() {
			out.limit = layer.limit()
		}
	}
	if k.Permission == requestsystem.PermissionApprove && (!primary || out.level != LevelAllowed) {
		// Any profile of the household could otherwise approve its own
		// requests.
		out.level = LevelOff
	}
	if p.admin {
		out.limit = nil
	}
	return out
}

// WiderThan reports whether p lets the account do anything live does not.
func (p Policy) WiderThan(live Policy) bool {
	if p.admin && !live.admin {
		return true
	}
	wider := func(k Key) bool {
		if k.Permission == requestsystem.PermissionRequest {
			// What such a setting comes to depends on the request settings and
			// limits beneath it. What those come to is compared elsewhere, and
			// here only whether they overrule it. Any difference may be a wider
			// one.
			return p.group != live.group || p.account != live.account || !p.layers[k].same(live.layers[k])
		}
		for _, primary := range []bool{true, false} {
			mine, theirs := p.allowance(k, primary), live.allowance(k, primary)
			if mine.level.rank() > theirs.level.rank() || mine.level.rank() > 0 && looserLimit(mine.limit, theirs.limit) {
				return true
			}
		}
		return false
	}
	for k := range p.layers {
		if wider(k) {
			return true
		}
	}
	for k := range live.layers {
		if wider(k) {
			return true
		}
	}
	return false
}

// looserLimit reports whether a allows a request b does not.
func looserLimit(a, b *requestsystem.Limit) bool {
	switch {
	case b == nil:
		return false
	case a == nil:
		return true
	}
	return a.Requests > b.Requests || a.Days < b.Days
}

// Narrowing is what a household set for one of its profiles.
type Narrowing map[Key]Setting

// LooserThan reports whether n lifts or loosens a restriction in live.
func (n Narrowing) LooserThan(live Narrowing) bool {
	for k, theirs := range live {
		mine := n[k]
		if theirs.Level.set() && (!mine.Level.set() || mine.Level.rank() > theirs.Level.rank()) ||
			looserLimit(mine.limit(), theirs.limit()) {
			return true
		}
	}
	return false
}

// row is one stored setting with the scope it belongs to.
type row struct {
	Scope       scopeKind          `json:"scope"`
	ProfileID   string             `json:"profile_id"`
	PluginID    string             `json:"plugin_id"`
	Permission  string             `json:"permission"`
	MediaType   string             `json:"media_type"`
	Level       Level              `json:"level"`
	LimitMode   requests.LimitMode `json:"limit_mode"`
	MaxRequests *int               `json:"max_requests"`
	WindowDays  *int               `json:"window_days"`
}

// divide sorts an account's rows into its policy and each profile's
// narrowing. Group rows count only for an account its group applies to.
func divide(rows []row, admin, grouped bool) (Policy, map[string]Narrowing) {
	policy := Policy{admin: admin, layers: map[Key]layers{}}
	profiles := map[string]Narrowing{}
	for _, r := range rows {
		k := Key{r.PluginID, r.Permission, r.MediaType}
		setting := Setting{r.Permission, r.MediaType, r.Level, r.LimitMode, r.MaxRequests, r.WindowDays}
		set := policy.layers[k]
		switch r.Scope {
		case scopeServer:
			set.server = setting
		case scopeGroup:
			if !grouped {
				continue
			}
			set.group = setting
		case scopeAccount:
			set.account = setting
		case scopeProfile:
			if profiles[r.ProfileID] == nil {
				profiles[r.ProfileID] = Narrowing{}
			}
			profiles[r.ProfileID][k] = setting
			continue
		default:
			continue
		}
		policy.layers[k] = set
	}
	return policy, profiles
}
