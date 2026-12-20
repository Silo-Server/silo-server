package historyimport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// The server-wide personal import policy. An admin decides what people may
// import watch history from on their own; admin-run imports
// (/admin/history-imports) never read it. The keys and their validation live
// in config (config.HistoryImportPersonalImportsSettingKey and
// config.HistoryImportBlockedWatchProvidersSettingKey), which this package
// cannot import.
const (
	SettingPersonalImports        = "history_import.personal_imports"
	SettingBlockedWatchProviders  = "history_import.blocked_watch_providers"
	PersonalImportsOff            = "off"
	PersonalImportsAdminSources   = "admin_sources"
	PersonalImportsOwnServers     = "own_servers"
	defaultPersonalImportsSetting = PersonalImportsOwnServers
)

// Refusals under the policy.
var (
	// ErrPersonalImportsOff: the admin turned personal imports off.
	ErrPersonalImportsOff = errors.New("personal imports are turned off")
	// ErrPersonalSourceNotAllowed: only sources the admin set up may be used,
	// and the request named the person's own server or account.
	ErrPersonalSourceNotAllowed = errors.New("personal imports are limited to sources an admin set up")
	// ErrPersonalPolicyUnavailable: the policy could not be read, so nothing
	// that depends on it was allowed.
	ErrPersonalPolicyUnavailable = errors.New("personal import policy unavailable")
	// ErrChildProfileImport: the request acts as a child profile, or writes
	// into one. A child profile never imports watch history on its own,
	// whatever the policy says; an admin-run import may still write into it.
	ErrChildProfileImport = errors.New("child profiles can't import watch history on their own")
	// ErrProfileRequired: a personal import operation acting for the
	// account, with no profile, on an account that has a child profile. The
	// request must name the profile it acts as, so a child profile can't
	// leave it out to act as the account.
	ErrProfileRequired = errors.New("choose a profile before importing watch history")
)

// Messages for the refusals, safe to show the person who was refused.
const (
	PersonalImportsOffMessage       = "Personal imports are turned off on this server."
	PersonalSourceNotAllowedMessage = "This server only allows imports from servers the admin set up."
	ChildProfileImportMessage       = "Child profiles can't import watch history on their own. An admin can import it for this profile."
)

// PersonalPolicyMessage returns the message for err when it is a refusal
// under the policy.
func PersonalPolicyMessage(err error) (string, bool) {
	switch {
	case errors.Is(err, ErrPersonalImportsOff):
		return PersonalImportsOffMessage, true
	case errors.Is(err, ErrPersonalSourceNotAllowed):
		return PersonalSourceNotAllowedMessage, true
	case errors.Is(err, ErrChildProfileImport):
		return ChildProfileImportMessage, true
	}
	return "", false
}

// PersonalPolicy is the effective personal import policy.
type PersonalPolicy struct {
	// PersonalImports is off, admin_sources or own_servers.
	PersonalImports string
	// BlockedWatchProviders are the watch-provider keys people may not import
	// history from, sorted. Any other provider is allowed.
	BlockedWatchProviders []string
	// blockAll is set when the stored list could not be read.
	blockAll bool
}

// DefaultPersonalPolicy is today's behavior: everything is allowed.
func DefaultPersonalPolicy() PersonalPolicy {
	return PersonalPolicy{PersonalImports: defaultPersonalImportsSetting, BlockedWatchProviders: []string{}}
}

// AdminSourcesAllowed reports whether people may import from the sources an
// admin set up.
func (p PersonalPolicy) AdminSourcesAllowed() bool {
	return p.PersonalImports == PersonalImportsAdminSources || p.PersonalImports == PersonalImportsOwnServers
}

// OwnServersAllowed reports whether people may import from their own Plex,
// Emby and Jellyfin servers and accounts.
func (p PersonalPolicy) OwnServersAllowed() bool {
	return p.PersonalImports == PersonalImportsOwnServers
}

// WatchProviderAllowed reports whether people may import history from the
// watch provider with key: never while personal imports are off, and not
// from a provider the admin blocked.
func (p PersonalPolicy) WatchProviderAllowed(key string) bool {
	return p.AdminSourcesAllowed() && !p.blockAll && !slices.Contains(p.BlockedWatchProviders, key)
}

// admit checks one personal import against the policy; adminSource reports
// whether it reads a source an admin set up.
func (p PersonalPolicy) admit(adminSource bool) error {
	switch {
	case !p.AdminSourcesAllowed():
		return ErrPersonalImportsOff
	case !adminSource && !p.OwnServersAllowed():
		return ErrPersonalSourceNotAllowed
	}
	return nil
}

// ParsePersonalPolicy reads the policy from the two stored setting values.
// Empty values are the defaults. A value the setting would refuse, which a
// validated write never stores, fails closed: an unknown mode reads as off,
// and an unreadable provider list blocks every provider.
func ParsePersonalPolicy(personalImports, blockedProviders string) PersonalPolicy {
	policy := DefaultPersonalPolicy()
	switch mode := strings.ToLower(strings.TrimSpace(personalImports)); mode {
	case "":
	case PersonalImportsOff, PersonalImportsAdminSources, PersonalImportsOwnServers:
		policy.PersonalImports = mode
	default:
		policy.PersonalImports = PersonalImportsOff
	}
	if raw := strings.TrimSpace(blockedProviders); raw != "" {
		var keys []string
		if err := json.Unmarshal([]byte(raw), &keys); err != nil {
			policy.blockAll = true
			return policy
		}
		for _, key := range keys {
			if key = strings.TrimSpace(key); key != "" && !slices.Contains(policy.BlockedWatchProviders, key) {
				policy.BlockedWatchProviders = append(policy.BlockedWatchProviders, key)
			}
		}
		slices.Sort(policy.BlockedWatchProviders)
	}
	return policy
}

// PersonalPolicyReader reads the policy from live settings on every call, so
// a change applies to the next request and to queued runs.
type PersonalPolicyReader struct {
	settings SettingReader
}

// NewPersonalPolicyReader reads the policy through settings.
func NewPersonalPolicyReader(settings SettingReader) *PersonalPolicyReader {
	return &PersonalPolicyReader{settings: settings}
}

// Read returns the effective policy. A nil reader is the default policy, as
// on a server that never wired one. A failed read is
// ErrPersonalPolicyUnavailable.
func (r *PersonalPolicyReader) Read(ctx context.Context) (PersonalPolicy, error) {
	if r == nil || r.settings == nil {
		return DefaultPersonalPolicy(), nil
	}
	if many, ok := r.settings.(settingManyReader); ok {
		// One read, so the two settings come from the same moment.
		values, err := many.GetMany(ctx, SettingPersonalImports, SettingBlockedWatchProviders)
		if err != nil {
			return PersonalPolicy{}, fmt.Errorf("%w: %w", ErrPersonalPolicyUnavailable, err)
		}
		return ParsePersonalPolicy(values[SettingPersonalImports], values[SettingBlockedWatchProviders]), nil
	}
	mode, err := r.settings.Get(ctx, SettingPersonalImports)
	if err != nil {
		return PersonalPolicy{}, fmt.Errorf("%w: %w", ErrPersonalPolicyUnavailable, err)
	}
	blocked, err := r.settings.Get(ctx, SettingBlockedWatchProviders)
	if err != nil {
		return PersonalPolicy{}, fmt.Errorf("%w: %w", ErrPersonalPolicyUnavailable, err)
	}
	return ParsePersonalPolicy(mode, blocked), nil
}

// settingManyReader reads several settings in one query.
type settingManyReader interface {
	GetMany(ctx context.Context, keys ...string) (map[string]string, error)
}

// ProviderImportAllowed reports whether people may import history from the
// watch provider with key (watchsync.ImportPolicy).
func (r *PersonalPolicyReader) ProviderImportAllowed(ctx context.Context, key string) (bool, error) {
	policy, err := r.Read(ctx)
	if err != nil {
		return false, err
	}
	return policy.WatchProviderAllowed(key), nil
}
