package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/access/review"
	"github.com/Silo-Server/silo-server/internal/plugins"
)

// Errors of the group mapping administration.
var (
	// ErrGroupMappingRevision: the mapping changed since the caller read it.
	ErrGroupMappingRevision = errors.New("the sign-in provider's group mapping changed")
	// ErrGroupMembershipUnsupported: the installation's sign-in provider
	// does not report group membership.
	ErrGroupMembershipUnsupported = errors.New("the sign-in provider does not report group membership")
	// ErrGroupMappingProviderInactive: the mapping can't be turned on while
	// the installation is not the enabled sign-in provider.
	ErrGroupMappingProviderInactive = errors.New("the plugin is not the enabled sign-in provider")
	// ErrGroupMappingReleasing: accounts are still moving to the fallback
	// group after the mapping was turned off.
	ErrGroupMappingReleasing = errors.New("the sign-in provider's group mapping is still being turned off")
)

// GroupMappingValidationError is a mapping write the server refused; Field
// names the offending member (fallback_access_group_id, rules[i]...).
type GroupMappingValidationError struct {
	Field   string
	Message string
}

func (e *GroupMappingValidationError) Error() string { return e.Field + ": " + e.Message }

// MaxGroupMappingRules bounds one installation's rules.
const MaxGroupMappingRules = 200

// maxSeenProviderGroups bounds the groups a mapping read lists.
const maxSeenProviderGroups = 500

// GroupMappingRule is one rule as an administrator writes it, in order.
type GroupMappingRule struct {
	ID                int64
	ProviderGroupID   string
	ProviderGroupName string
	AccessGroupID     int64
}

// SeenProviderGroup is a group the provider reported for at least one
// linked account under the current source.
type SeenProviderGroup struct {
	ID         string
	Name       string
	Accounts   int
	LastSeenAt time.Time
}

// GroupMapping is a sign-in provider's group mapping as administrators see it.
type GroupMapping struct {
	InstallationID int
	// Supported: the installation's sign-in capability reports group
	// membership (manifest metadata group_membership).
	Supported bool
	// ProviderActive: the installation is enabled and its sign-in binding is
	// the enabled primary (non-network) provider.
	ProviderActive bool
	State          string
	// Revision is 0 before the mapping was first saved.
	Revision int64
	// FallbackGroupID is the stored fallback, or the server's default access
	// group before the mapping was first saved (0 when there is none).
	FallbackGroupID int64
	// Source is the group namespace the rules were written for; CurrentSource
	// the one the provider reported most recently ("" when none yet).
	Source        string
	CurrentSource string
	Rules         []GroupMappingRule
	SeenGroups    []SeenProviderGroup
	// ManagedAccounts: linked user accounts the rules place;
	// PinnedAccounts: linked user accounts an administrator keeps.
	ManagedAccounts int
	PinnedAccounts  int
}

// GroupMappingInput replaces a mapping. Revision is the one the caller read
// (0 for a mapping never saved).
type GroupMappingInput struct {
	Revision        int64
	Enabled         bool
	FallbackGroupID int64
	Source          string
	Rules           []GroupMappingRule
}

// GroupMappingAccount is a user account linked to the installation.
type GroupMappingAccount struct {
	UserID        int
	Username      string
	AccessGroupID *int64
	Pinned        bool
	// Groups is the latest membership the provider reported (nil when none);
	// ExpectedGroupID the access group the mapping's rules would give it now
	// (nil without a saved mapping).
	Groups        []ProviderGroup
	GroupsSeenAt  *time.Time
	ExpectedGroup *int64
	ExpectedRule  int64
	Reason        string
}

// AccountGroupManagement is how an account's access group is owned.
type AccountGroupManagement struct {
	UserID  int
	Pinned  bool
	Pending bool
	// Provider is the sign-in provider whose mapping governs the account, nil
	// when no linked provider has one.
	Provider *AccountGroupProvider
}

// AccountGroupProvider is the mapped provider an account is linked to.
type AccountGroupProvider struct {
	InstallationID int
	PluginID       string
	MappingState   string
	// Managed: the rules place this account now (a user account, not
	// pinned, the mapping on and the provider active).
	Managed       bool
	Groups        []ProviderGroup
	GroupsSeenAt  *time.Time
	ExpectedGroup int64
	ExpectedRule  int64
	Reason        string
}

// supportsGroupMembershipSQL is true when installation $1 declares an auth
// provider capability that reports group membership. An install stores the
// capability's manifest metadata under the row's "metadata" key
// (plugins.CapabilityRecordsFromManifest).
const supportsGroupMembershipSQL = `EXISTS (SELECT 1 FROM plugin_capabilities c
	WHERE c.plugin_installation_id = $1 AND c.capability_type = 'auth_provider.v1'
		AND c.metadata->'metadata'->'group_membership' = 'true'::jsonb)`

// GroupMapping reads an installation's mapping with what an administrator
// needs to edit it: whether it can be turned on, the groups seen, and how
// many linked accounts it manages. Errors: plugins.ErrInstallationNotFound.
func (r *AccountResolver) GroupMapping(ctx context.Context, installationID int) (GroupMapping, error) {
	out := GroupMapping{InstallationID: installationID, State: GroupMappingOff}
	err := r.pool.QueryRow(ctx, `SELECT `+supportsGroupMembershipSQL+`,
			EXISTS (SELECT 1 FROM plugin_auth_bindings b WHERE b.plugin_installation_id = p.id AND b.enabled
				AND NOT `+plugins.AuthBindingIsNetworkSQL("b.plugin_installation_id", "b.capability_id")+`) AND p.enabled,
			COALESCE((SELECT id FROM access_groups WHERE is_default LIMIT 1), 0)
		FROM plugin_installations p WHERE p.id = $1`, installationID).
		Scan(&out.Supported, &out.ProviderActive, &out.FallbackGroupID)
	if errors.Is(err, pgx.ErrNoRows) {
		return GroupMapping{}, plugins.ErrInstallationNotFound
	}
	if err != nil {
		return GroupMapping{}, fmt.Errorf("reading the sign-in provider: %w", err)
	}
	m, err := loadGroupMapping(ctx, r.pool, installationID, false)
	if err != nil {
		return GroupMapping{}, err
	}
	if m != nil {
		out.State, out.Revision, out.FallbackGroupID, out.Source = m.State, m.Revision, m.FallbackGroupID, m.Source
		for _, rule := range m.Rules {
			out.Rules = append(out.Rules, GroupMappingRule{ID: rule.ID, ProviderGroupID: rule.ProviderGroupID, ProviderGroupName: rule.ProviderGroupName, AccessGroupID: rule.AccessGroupID})
		}
	}
	err = r.pool.QueryRow(ctx, `SELECT `+currentSourceSQL+`,
		count(*) FILTER (WHERE NOT u.access_group_pinned),
		count(*) FILTER (WHERE u.access_group_pinned)
		FROM (SELECT DISTINCT i.user_id FROM plugin_auth_identities i WHERE i.plugin_installation_id = $1) linked
		JOIN users u ON u.id = linked.user_id AND u.role = 'user'`, installationID).
		Scan(&out.CurrentSource, &out.ManagedAccounts, &out.PinnedAccounts)
	if err != nil {
		return GroupMapping{}, fmt.Errorf("counting the provider's accounts: %w", err)
	}
	if out.State != GroupMappingOn || !out.ProviderActive {
		out.ManagedAccounts = 0
	}
	rows, err := r.pool.Query(ctx, `SELECT g->>'id', max(COALESCE(g->>'name', '')), count(*)::int, max(i.group_membership_seen_at)
		FROM plugin_auth_identities i CROSS JOIN LATERAL jsonb_array_elements(i.group_membership) g
		WHERE i.plugin_installation_id = $1 AND i.group_membership IS NOT NULL AND i.group_membership_source = $2
		GROUP BY 1 ORDER BY 3 DESC, 1 LIMIT $3`, installationID, out.CurrentSource, maxSeenProviderGroups)
	if err != nil {
		return GroupMapping{}, fmt.Errorf("listing the provider's groups: %w", err)
	}
	out.SeenGroups, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (SeenProviderGroup, error) {
		var g SeenProviderGroup
		err := row.Scan(&g.ID, &g.Name, &g.Accounts, &g.LastSeenAt)
		return g, err
	})
	if err != nil {
		return GroupMapping{}, fmt.Errorf("listing the provider's groups: %w", err)
	}
	return out, nil
}

// SaveGroupMapping replaces an installation's mapping when in.Revision is
// still current. Turning it off moves every account it placed to the
// fallback group before returning; saving it on asks the provider about
// every managed account at the next scheduled pass, in the same
// transaction, and applies the rules to accounts with a recorded membership
// after it commits. Errors:
// plugins.ErrInstallationNotFound, ErrGroupMappingRevision,
// ErrGroupMembershipUnsupported, ErrGroupMappingProviderInactive,
// ErrGroupMappingReleasing, *GroupMappingValidationError.
func (r *AccountResolver) SaveGroupMapping(ctx context.Context, installationID int, in GroupMappingInput) (GroupMapping, error) {
	if err := validateGroupMappingRules(in.Rules); err != nil {
		return GroupMapping{}, err
	}
	var state, previous string
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		// Rule edits take the access-group lock before the mapping row, as
		// sign-ins do, and it keeps a referenced group from being deleted.
		if err := lockAccessGroups(ctx, tx); err != nil {
			return err
		}
		var supported, active bool
		err := tx.QueryRow(ctx, `SELECT `+supportsGroupMembershipSQL+`,
				p.enabled AND EXISTS (SELECT 1 FROM plugin_auth_bindings b WHERE b.plugin_installation_id = p.id AND b.enabled
					AND NOT `+plugins.AuthBindingIsNetworkSQL("b.plugin_installation_id", "b.capability_id")+`)
			FROM plugin_installations p WHERE p.id = $1 FOR SHARE OF p`, installationID).Scan(&supported, &active)
		if errors.Is(err, pgx.ErrNoRows) {
			return plugins.ErrInstallationNotFound
		}
		if err != nil {
			return fmt.Errorf("reading the sign-in provider: %w", err)
		}
		if !supported {
			return ErrGroupMembershipUnsupported
		}
		if in.Enabled {
			// Before the mapping row, which a sign-in takes while it holds
			// its identity row. A save that fails below rolls this back.
			if err := requestGroupRecheck(ctx, tx, installationID, nil, true); err != nil {
				return err
			}
		}
		var revision int64
		previous = GroupMappingOff
		err = tx.QueryRow(ctx, `SELECT state, revision FROM plugin_auth_group_mappings
			WHERE plugin_installation_id = $1 FOR UPDATE`, installationID).Scan(&previous, &revision)
		exists := err == nil
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("reading the group mapping: %w", err)
		}
		if revision != in.Revision {
			return ErrGroupMappingRevision
		}
		state = GroupMappingOff
		switch {
		case in.Enabled && previous == GroupMappingReleasing:
			return ErrGroupMappingReleasing
		case in.Enabled && !active:
			return ErrGroupMappingProviderInactive
		case in.Enabled:
			state = GroupMappingOn
		case previous != GroupMappingOff:
			// Accounts move to the fallback group after this commits; nothing
			// assigns a tier from the rules meanwhile.
			state = GroupMappingReleasing
		}
		if err := requireAccessGroups(ctx, tx, in); err != nil {
			return err
		}
		if err := writeGroupMappingRow(ctx, tx, installationID, exists, state, in); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM plugin_auth_group_rules WHERE plugin_installation_id = $1`, installationID); err != nil {
			return fmt.Errorf("replacing the group rules: %w", err)
		}
		for i, rule := range in.Rules {
			if _, err := tx.Exec(ctx, `INSERT INTO plugin_auth_group_rules
				(plugin_installation_id, position, provider_group_id, provider_group_name, access_group_id)
				VALUES ($1, $2, $3, $4, $5)`, installationID, i, rule.ProviderGroupID, rule.ProviderGroupName, rule.AccessGroupID); err != nil {
				return fmt.Errorf("saving group rule %d: %w", i, err)
			}
		}
		return nil
	})
	if err != nil {
		return GroupMapping{}, err
	}
	rules, _ := json.Marshal(in.Rules)
	auditAuthEvent(ctx, "group_mapping_changed", auditInstallationID, installationID, "state", state,
		"fallback_access_group_id", in.FallbackGroupID, "source", in.Source, "rules", string(rules))
	switch state {
	case GroupMappingReleasing:
		if err := r.releaseAccounts(ctx, installationID); err != nil {
			return GroupMapping{}, err
		}
		if err := r.finishReleases(ctx, nil); err != nil {
			return GroupMapping{}, err
		}
	case GroupMappingOn:
		// The rules are saved; an account they couldn't place yet stays
		// pending for the scheduled pass, which counts it if it fails again.
		if err := r.applyGroupMapping(ctx, installationID, nil); ctx.Err() != nil {
			return GroupMapping{}, ctx.Err()
		} else if err != nil {
			slog.WarnContext(ctx, "group rules saved; placing some accounts failed and the scheduled pass retries them", "component", "auth",
				auditInstallationID, installationID, "error", err)
		}
	}
	return r.GroupMapping(ctx, installationID)
}

// writeGroupMappingRow updates the mapping row read FOR UPDATE, or inserts
// the first one. Two first saves both read no row; the later insert finds the
// earlier one and fails as a stale revision rather than replacing it.
func writeGroupMappingRow(ctx context.Context, tx pgx.Tx, installationID int, exists bool, state string, in GroupMappingInput) error {
	if exists {
		if _, err := tx.Exec(ctx, `UPDATE plugin_auth_group_mappings SET state = $2,
				fallback_access_group_id = $3, source = $4, revision = revision + 1, updated_at = NOW()
			WHERE plugin_installation_id = $1`, installationID, state, in.FallbackGroupID, in.Source); err != nil {
			return fmt.Errorf("saving the group mapping: %w", err)
		}
		return nil
	}
	tag, err := tx.Exec(ctx, `INSERT INTO plugin_auth_group_mappings (plugin_installation_id, state, fallback_access_group_id, source)
		VALUES ($1, $2, $3, $4) ON CONFLICT (plugin_installation_id) DO NOTHING`,
		installationID, state, in.FallbackGroupID, in.Source)
	if err != nil {
		return fmt.Errorf("saving the group mapping: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrGroupMappingRevision
	}
	return nil
}

// validateGroupMappingRules checks what can be checked without the database.
func validateGroupMappingRules(rules []GroupMappingRule) error {
	if len(rules) > MaxGroupMappingRules {
		return &GroupMappingValidationError{Field: "rules", Message: fmt.Sprintf("at most %d rules", MaxGroupMappingRules)}
	}
	seen := make(map[string]int, len(rules))
	for i, rule := range rules {
		field := fmt.Sprintf("rules[%d].provider_group_id", i)
		if rule.ProviderGroupID == "" {
			return &GroupMappingValidationError{Field: field, Message: "a provider group is required"}
		}
		if first, dup := seen[rule.ProviderGroupID]; dup {
			return &GroupMappingValidationError{Field: field, Message: fmt.Sprintf("the same provider group as rule %d", first+1)}
		}
		seen[rule.ProviderGroupID] = i
	}
	return nil
}

// requireAccessGroups refuses a fallback or rule target that doesn't exist.
func requireAccessGroups(ctx context.Context, tx pgx.Tx, in GroupMappingInput) error {
	ids := make([]int64, 0, len(in.Rules)+1)
	ids = append(ids, in.FallbackGroupID)
	for _, rule := range in.Rules {
		ids = append(ids, rule.AccessGroupID)
	}
	rows, err := tx.Query(ctx, `SELECT id FROM access_groups WHERE id = ANY($1)`, ids)
	if err != nil {
		return fmt.Errorf("reading access groups: %w", err)
	}
	found, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return fmt.Errorf("reading access groups: %w", err)
	}
	exists := make(map[int64]bool, len(found))
	for _, id := range found {
		exists[id] = true
	}
	if !exists[in.FallbackGroupID] {
		return &GroupMappingValidationError{Field: "fallback_access_group_id", Message: "no such access group"}
	}
	for i, rule := range in.Rules {
		if !exists[rule.AccessGroupID] {
			return &GroupMappingValidationError{Field: fmt.Sprintf("rules[%d].access_group_id", i), Message: "no such access group"}
		}
	}
	return nil
}

// applyGroupMapping places the installation's managed accounts (only
// userIDs when not nil) that have a recorded membership, so a saved rule
// takes effect without waiting for each person's next sign-in. The change
// that handed the accounts to the rules already asked the provider about
// them (requestGroupRecheck); an account with no recorded membership keeps
// its group until the provider answers. An account whose placement fails
// stays pending for the scheduled pass and doesn't stop the others; the
// error reports every failure.
func (r *AccountResolver) applyGroupMapping(ctx context.Context, installationID int, userIDs []int) error {
	extra, args := "i.group_membership_seen_at IS NOT NULL", []any(nil)
	if userIDs != nil {
		extra, args = extra+" AND i.user_id = ANY($2)", []any{userIDs}
	}
	targets, err := r.linkedAccounts(ctx, installationID, extra, args...)
	if err != nil {
		return err
	}
	var errs []error
	for _, t := range targets {
		if _, err := r.placeAccount(ctx, installationID, t.identityID, t.userID); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// GroupMappingAccounts lists the user accounts linked to the installation in
// user id order after afterUserID, with what the mapping would give each.
// pinned narrows the list when not nil. Errors:
// plugins.ErrInstallationNotFound.
func (r *AccountResolver) GroupMappingAccounts(ctx context.Context, installationID, afterUserID, limit int, pinned *bool) ([]GroupMappingAccount, bool, error) {
	var exists bool
	if err := r.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM plugin_installations WHERE id = $1)`, installationID).Scan(&exists); err != nil {
		return nil, false, fmt.Errorf("reading the sign-in provider: %w", err)
	}
	if !exists {
		return nil, false, plugins.ErrInstallationNotFound
	}
	m, err := loadGroupMapping(ctx, r.pool, installationID, false)
	if err != nil {
		return nil, false, err
	}
	maxAge, err := absoluteSessionAge(ctx, r.pool)
	if err != nil {
		return nil, false, err
	}
	rows, err := r.pool.Query(ctx, `SELECT DISTINCT ON (u.id) u.id, u.username, u.access_group_id, u.access_group_pinned,
			i.group_membership, i.group_membership_source, i.group_membership_seen_at
		FROM plugin_auth_identities i JOIN users u ON u.id = i.user_id
		WHERE i.plugin_installation_id = $1 AND u.role = 'user' AND u.id > $2
			AND ($3::boolean IS NULL OR u.access_group_pinned = $3)
		ORDER BY u.id, i.group_membership_seen_at DESC NULLS LAST
		LIMIT $4`, installationID, afterUserID, pinned, limit+1)
	if err != nil {
		return nil, false, fmt.Errorf("listing the provider's accounts: %w", err)
	}
	type row struct {
		account GroupMappingAccount
		raw     []byte
		source  string
	}
	scanned, err := pgx.CollectRows(rows, func(cr pgx.CollectableRow) (row, error) {
		var out row
		err := cr.Scan(&out.account.UserID, &out.account.Username, &out.account.AccessGroupID, &out.account.Pinned,
			&out.raw, &out.source, &out.account.GroupsSeenAt)
		return out, err
	})
	if err != nil {
		return nil, false, fmt.Errorf("listing the provider's accounts: %w", err)
	}
	hasMore := len(scanned) > limit
	if hasMore {
		scanned = scanned[:limit]
	}
	now := time.Now()
	currentSource, err := providerCurrentSource(ctx, r.pool, installationID)
	if err != nil {
		return nil, false, err
	}
	accounts := make([]GroupMappingAccount, 0, len(scanned))
	for _, s := range scanned {
		a := s.account
		membership, err := decodeMembership(s.raw, s.source)
		if err != nil {
			return nil, false, err
		}
		if membership != nil {
			a.Groups = membership.Groups
		}
		if m != nil {
			d := decideForMapping(m, membership, a.GroupsSeenAt, now, maxAge, currentSource)
			a.ExpectedGroup, a.ExpectedRule, a.Reason = &d.GroupID, d.RuleID, d.Reason
		}
		accounts = append(accounts, a)
	}
	return accounts, hasMore, nil
}

// groupReasonSourceChanged: the provider reports groups from another
// namespace than the rules were written for; the account keeps its group.
const groupReasonSourceChanged = "source_changed"

// decideForMapping is decideAccessGroup with the source check sync applies.
// currentSource is the namespace the provider reads groups from now (its
// latest answer). Membership from another source than the rules' is either
// the provider's current namespace, which the rules wait for an
// administrator to confirm (the account keeps its group while that
// membership is recent; once it is stale, the fallback group), or an older
// one the rules no longer use, which counts as unknown.
func decideForMapping(m *groupMapping, membership *GroupMembership, seenAt *time.Time, now time.Time, maxAge time.Duration, currentSource string) groupDecision {
	if membership != nil && m.Source != "" && membership.Source != m.Source {
		if membership.Source != currentSource {
			membership = nil
		} else if seenAt != nil && now.Sub(*seenAt) <= maxAge {
			return groupDecision{Reason: groupReasonSourceChanged}
		}
	}
	return decideAccessGroup(m, membership, seenAt, now, maxAge)
}

// providerCurrentSource is the group namespace of the installation's latest
// recorded membership: where the provider reads groups from now.
func providerCurrentSource(ctx context.Context, db dbQuerier, installationID int) (string, error) {
	var source string
	if err := db.QueryRow(ctx, `SELECT `+currentSourceSQL, installationID).Scan(&source); err != nil {
		return "", fmt.Errorf("reading the provider's group source: %w", err)
	}
	return source, nil
}

// currentSourceSQL selects providerCurrentSource for installation $1.
const currentSourceSQL = `COALESCE((SELECT group_membership_source FROM plugin_auth_identities
			WHERE plugin_installation_id = $1 AND group_membership IS NOT NULL
			ORDER BY group_membership_seen_at DESC NULLS LAST, id DESC LIMIT 1), '')`

// AdoptGroupMappingAccounts hands the access group of the listed user
// accounts linked to the installation to its rules: it unpins them and asks
// the provider about all of them at the next scheduled pass in one
// transaction, then applies the rules to those with a recorded membership.
// It returns how many it unpinned.
// The rules apply to every listed account that is unpinned, so a repeat
// finishes an adoption whose application failed. Errors:
// plugins.ErrInstallationNotFound.
func (r *AccountResolver) AdoptGroupMappingAccounts(ctx context.Context, installationID int, userIDs []int) (int, error) {
	var exists bool
	if err := r.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM plugin_installations WHERE id = $1)`, installationID).Scan(&exists); err != nil {
		return 0, fmt.Errorf("reading the sign-in provider: %w", err)
	}
	if !exists {
		return 0, plugins.ErrInstallationNotFound
	}
	var adopted []int
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		// Account rows before identity rows, as a sign-in takes them. Every
		// listed account is locked here, in id order, before the re-check
		// request marks the unpinned ones.
		if err := lockAccessGroups(ctx, tx); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `UPDATE users SET access_group_pinned = false, updated_at = NOW()
			WHERE access_group_pinned AND id IN (SELECT u.id FROM users u
				WHERE u.id = ANY($2) AND u.role = 'user'
					AND EXISTS (SELECT 1 FROM plugin_auth_identities i WHERE i.user_id = u.id AND i.plugin_installation_id = $1)
				ORDER BY u.id FOR NO KEY UPDATE)
			RETURNING id`, installationID, userIDs)
		if err != nil {
			return fmt.Errorf("adopting accounts: %w", err)
		}
		if adopted, err = pgx.CollectRows(rows, pgx.RowTo[int]); err != nil {
			return fmt.Errorf("adopting accounts: %w", err)
		}
		return requestGroupRecheck(ctx, tx, installationID, userIDs, false)
	})
	if err != nil {
		return 0, err
	}
	for _, id := range adopted {
		auditAuthEvent(ctx, "access_group_pin_changed", auditUserID, id, auditInstallationID, installationID, "pinned", false, auditMethod, "adopt")
	}
	return len(adopted), r.applyGroupMapping(ctx, installationID, userIDs)
}

// AccountGroupManagement reports who owns an account's access group: an
// administrator (pinned) or a linked sign-in provider's rules. Errors:
// ErrNotFound.
func (r *AccountResolver) AccountGroupManagement(ctx context.Context, userID int) (AccountGroupManagement, error) {
	out := AccountGroupManagement{UserID: userID}
	var role string
	err := r.pool.QueryRow(ctx, `SELECT role, access_group_pinned, access_group_assignment_pending FROM users WHERE id = $1`, userID).
		Scan(&role, &out.Pinned, &out.Pending)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, ErrNotFound
	}
	if err != nil {
		return out, fmt.Errorf("reading the account: %w", err)
	}
	// The identity at an installation with a mapping: the one whose rules
	// assign (on, at an active provider) first, then one that is on, then
	// the most recently answered.
	var (
		identityID int64
		raw        []byte
		source     string
		provider   AccountGroupProvider
	)
	err = r.pool.QueryRow(ctx, `SELECT i.id, i.plugin_installation_id, p.plugin_id, m.state,
			i.group_membership, i.group_membership_source, i.group_membership_seen_at
		FROM plugin_auth_identities i
		JOIN plugin_auth_group_mappings m ON m.plugin_installation_id = i.plugin_installation_id
		JOIN plugin_installations p ON p.id = i.plugin_installation_id
		WHERE i.user_id = $1
		ORDER BY (m.state = 'on' AND `+mappingProviderActiveSQL("m")+`) DESC, m.state = 'on' DESC,
			i.group_membership_seen_at DESC NULLS LAST, i.id DESC LIMIT 1`, userID).
		Scan(&identityID, &provider.InstallationID, &provider.PluginID, &provider.MappingState, &raw, &source, &provider.GroupsSeenAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, fmt.Errorf("reading the account's sign-in provider: %w", err)
	}
	m, err := loadGroupMapping(ctx, r.pool, provider.InstallationID, false)
	if err != nil || m == nil {
		return out, err
	}
	membership, err := decodeMembership(raw, source)
	if err != nil {
		return out, err
	}
	if membership != nil {
		provider.Groups = membership.Groups
	}
	maxAge, err := absoluteSessionAge(ctx, r.pool)
	if err != nil {
		return out, err
	}
	currentSource, err := providerCurrentSource(ctx, r.pool, provider.InstallationID)
	if err != nil {
		return out, err
	}
	d := decideForMapping(m, membership, provider.GroupsSeenAt, time.Now(), maxAge, currentSource)
	provider.ExpectedGroup, provider.ExpectedRule, provider.Reason = d.GroupID, d.RuleID, d.Reason
	provider.Managed = role == "user" && !out.Pinned && m.assigns()
	out.Provider = &provider
	return out, nil
}

// SetAccessGroupPinned pins an account's access group to what an
// administrator set, or hands it back to its sign-in provider's rules, which
// then apply at once when the provider has reported the account's groups and
// otherwise at the next scheduled pass, which the unpin asks for. Both are one
// transaction, so what a review of live TV access shows is what is saved, and an
// account the rules can't place stays pinned. A placement that waits for the
// provider is its rules' alone, as at a sign-in. Unpinning an unpinned account
// applies the rules again. Errors: ErrNotFound.
func (r *AccountResolver) SetAccessGroupPinned(ctx context.Context, userID int, pinned bool) (AccountGroupManagement, error) {
	before, err := r.AccountGroupManagement(ctx, userID)
	if err != nil {
		return AccountGroupManagement{}, err
	}
	var changed bool
	var events []*auditEvent
	err = pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if err := review.Lock(ctx, tx); err != nil {
			return err
		}
		// Before the review reads who has what: a sign-in or the sweep can be
		// moving the account.
		if err := lockAccessGroups(ctx, tx); err != nil {
			return err
		}
		if _, err := lockUser(ctx, tx, userID); err != nil {
			return err
		}
		return review.Run(ctx, tx, func() error {
			tag, err := tx.Exec(ctx, `UPDATE users SET access_group_pinned = $2, updated_at = NOW()
				WHERE id = $1 AND access_group_pinned <> $2`, userID, pinned)
			if err != nil {
				return fmt.Errorf("changing the access group pin: %w", err)
			}
			changed = tag.RowsAffected() > 0
			if pinned {
				return nil
			}
			if err := requestGroupRecheck(ctx, tx, 0, []int{userID}, false); err != nil {
				return err
			}
			if before.Provider == nil {
				return nil
			}
			rows, err := tx.Query(ctx, `SELECT id FROM plugin_auth_identities
				WHERE plugin_installation_id = $1 AND user_id = $2 AND group_membership_seen_at IS NOT NULL ORDER BY id`, before.Provider.InstallationID, userID)
			if err != nil {
				return fmt.Errorf("finding the provider's account: %w", err)
			}
			identities, err := pgx.CollectRows(rows, pgx.RowTo[int64])
			if err != nil {
				return fmt.Errorf("finding the provider's account: %w", err)
			}
			for _, identity := range identities {
				event, placeErr, err := placeAccountIn(ctx, tx, before.Provider.InstallationID, identity, userID)
				if err := errors.Join(err, placeErr); err != nil {
					return err
				}
				if event != nil {
					events = append(events, event)
				}
			}
			return nil
		})
	})
	if err != nil {
		return AccountGroupManagement{}, err
	}
	if changed {
		attrs := []any{auditUserID, userID, "pinned", pinned, auditMethod, "pin"}
		if before.Provider != nil {
			attrs = append(attrs, auditInstallationID, before.Provider.InstallationID)
		}
		auditAuthEvent(ctx, "access_group_pin_changed", attrs...)
	}
	for _, event := range events {
		r.accountPlaced(ctx, userID, event)
	}
	return r.AccountGroupManagement(ctx, userID)
}

// GroupMappings is the group mapping administration of the resolver behind
// the re-checks.
func (r *ProviderRecheck) GroupMappings() *AccountResolver {
	if r == nil {
		return nil
	}
	return r.resolver
}
