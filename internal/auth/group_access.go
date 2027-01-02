package auth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/plugins"
)

// Group mapping states (plugin_auth_group_mappings.state).
const (
	GroupMappingOff       = "off"
	GroupMappingOn        = "on"
	GroupMappingReleasing = "releasing"
)

// Audit keys of access_group_changed.
const (
	auditReason = "reason"
	auditMethod = "method"
)

// Why a provider-managed account got its access group (audit "reason").
const (
	groupReasonRule    = "rule"
	groupReasonNoMatch = "no_match"
	groupReasonStale   = "stale"
	groupReasonUnknown = "unknown"
	// The provider refused the account on re-check.
	groupReasonRefused = "refused"
	// The rules no longer assign: the account goes where a release puts it.
	groupReasonReleased = "provider_released"
)

// groupMapping is one sign-in provider's access-group mapping.
type groupMapping struct {
	InstallationID  int
	State           string
	Revision        int64
	FallbackGroupID int64
	Source          string
	// Active: the installation is an enabled primary sign-in provider. A
	// mapping on a disabled or network provider assigns nothing.
	Active bool
	Rules  []groupRule
}

// groupRule maps one provider group to an access group. Rules apply in
// Position order; the first group the person is in wins.
type groupRule struct {
	ID                int64
	Position          int
	ProviderGroupID   string
	ProviderGroupName string
	AccessGroupID     int64
}

// assigns reports whether the mapping places accounts now.
func (m *groupMapping) assigns() bool {
	return m != nil && m.State == GroupMappingOn && m.Active
}

// mappingProviderActiveSQL is true when the installation of the mapping row
// alias is an enabled primary (not network) sign-in provider.
func mappingProviderActiveSQL(alias string) string {
	return `EXISTS (SELECT 1 FROM plugin_installations p
				JOIN plugin_auth_bindings b ON b.plugin_installation_id = p.id AND b.enabled
				WHERE p.id = ` + alias + `.plugin_installation_id AND p.enabled
					AND NOT ` + plugins.AuthBindingIsNetworkSQL("b.plugin_installation_id", "b.capability_id") + `)`
}

// releasesSQL is true for a mapping row alias whose accounts must go to the
// fallback group: one being turned off, or one still on whose provider was
// turned off by a path that didn't release it (declarative provisioning, or
// a release that failed after the change committed).
func releasesSQL(alias string) string {
	return `(` + alias + `.state = 'releasing' OR (` + alias + `.state = 'on' AND NOT ` + mappingProviderActiveSQL(alias) + `))`
}

// assigningIdentitiesSQL selects (installation, identity) for the
// identities of account userCol at installations other than installationCol
// whose mapping assigns (on, with an active provider), while the mapping of
// installationCol doesn't. A release hands such an account to that mapping
// (placeElsewhere), so the release of a provider switched away from can't
// undo the placement by the one that replaced it.
func assigningIdentitiesSQL(userCol, installationCol string) string {
	return `SELECT oi.plugin_installation_id, oi.id FROM plugin_auth_identities oi
		JOIN plugin_auth_group_mappings om ON om.plugin_installation_id = oi.plugin_installation_id
		WHERE oi.user_id = ` + userCol + ` AND oi.plugin_installation_id <> ` + installationCol + `
			AND om.state = 'on' AND ` + mappingProviderActiveSQL("om") + `
			AND NOT EXISTS (SELECT 1 FROM plugin_auth_group_mappings xm WHERE xm.plugin_installation_id = ` + installationCol + `
				AND xm.state = 'on' AND ` + mappingProviderActiveSQL("xm") + `)`
}

// releases reports releasesSQL for a loaded mapping.
func (m *groupMapping) releases() bool {
	return m != nil && (m.State == GroupMappingReleasing || (m.State == GroupMappingOn && !m.Active))
}

// loadGroupMapping reads an installation's mapping and rules, or nil when it
// has none. share takes the mapping row FOR SHARE, so a rule edit (FOR
// UPDATE) can't change it before the caller's transaction ends.
func loadGroupMapping(ctx context.Context, db dbQuerier, installationID int, share bool) (*groupMapping, error) {
	lock := ""
	if share {
		lock = " FOR SHARE OF m"
	}
	m := &groupMapping{InstallationID: installationID}
	err := db.QueryRow(ctx, `SELECT m.state, m.revision, m.fallback_access_group_id, m.source, `+mappingProviderActiveSQL("m")+`
		FROM plugin_auth_group_mappings m WHERE m.plugin_installation_id = $1`+lock, installationID).
		Scan(&m.State, &m.Revision, &m.FallbackGroupID, &m.Source, &m.Active)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading the provider's group mapping: %w", err)
	}
	rows, err := db.Query(ctx, `SELECT id, position, provider_group_id, provider_group_name, access_group_id
		FROM plugin_auth_group_rules WHERE plugin_installation_id = $1 ORDER BY position`, installationID)
	if err != nil {
		return nil, fmt.Errorf("reading the provider's group rules: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var r groupRule
		if err := rows.Scan(&r.ID, &r.Position, &r.ProviderGroupID, &r.ProviderGroupName, &r.AccessGroupID); err != nil {
			return nil, fmt.Errorf("scanning group rule: %w", err)
		}
		m.Rules = append(m.Rules, r)
	}
	return m, rows.Err()
}

// groupDecision is the access group a mapping picks for one account.
type groupDecision struct {
	GroupID int64
	// RuleID is the matching rule, 0 for the fallback group.
	RuleID int64
	Reason string
}

// decideAccessGroup picks an account's access group from its membership.
// Membership that is unknown, or older than maxAge (the absolute session
// age), grants nothing: the account gets the fallback group, which is the
// floor every rule grants upward from.
func decideAccessGroup(m *groupMapping, membership *GroupMembership, seenAt *time.Time, now time.Time, maxAge time.Duration) groupDecision {
	fallback := groupDecision{GroupID: m.FallbackGroupID}
	switch {
	case membership == nil:
		fallback.Reason = groupReasonUnknown
		return fallback
	case seenAt == nil || now.Sub(*seenAt) > maxAge:
		fallback.Reason = groupReasonStale
		return fallback
	}
	for _, rule := range m.Rules {
		if membership.Has(rule.ProviderGroupID) {
			return groupDecision{GroupID: rule.AccessGroupID, RuleID: rule.ID, Reason: groupReasonRule}
		}
	}
	fallback.Reason = groupReasonNoMatch
	return fallback
}

// groupSyncInput is one provider answer about an account.
type groupSyncInput struct {
	InstallationID int
	IdentityID     int64
	// Fresh is the membership in this answer, nil when the provider didn't
	// establish one; FreshSeq orders it against the recorded one (0: newest).
	Fresh    *GroupMembership
	FreshSeq int64
	// Method is the audit method: sign_in, recheck or sweep.
	Method string
	// Refused: the provider refused the account (disabled, not found, not
	// permitted). It no longer vouches for the person, so the account gets
	// the fallback group whatever membership was recorded.
	Refused bool
	// Created: the sign-in created the account. CreatedInFallback: it
	// created it in the fallback group of the mapping it read without a lock
	// (createAccount).
	Created, CreatedInFallback bool
	// HandedOver: another provider's release handed the account to these
	// rules (placeElsewhere). Like a created account, it holds no tier from
	// them to keep.
	HandedOver bool
}

// groupMembershipRequired reports whether the identity's account takes its
// access group from the installation's rules, so a re-check must confirm the
// account's groups rather than only that it exists.
func groupMembershipRequired(ctx context.Context, db dbQuerier, identity *LinkedIdentity) (bool, error) {
	var required bool
	err := db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM plugin_auth_group_mappings m, users u
		WHERE m.plugin_installation_id = $1 AND m.state = $3 AND u.id = $2
			AND u.role = 'user' AND NOT u.access_group_pinned)`,
		identity.InstallationID, identity.UserID, GroupMappingOn).Scan(&required)
	if err != nil {
		return false, fmt.Errorf("reading whether the account's groups are needed: %w", err)
	}
	return required, nil
}

// lockAccessGroups takes the access-group lock every account-group writer
// takes before an account row (admin edits, group policy propagation), so a
// provider sync can't deadlock with them or write a group being deleted.
func lockAccessGroups(ctx context.Context, tx pgx.Tx) error {
	if _, err := tx.Exec(ctx, `LOCK TABLE access_groups IN SHARE MODE`); err != nil {
		return fmt.Errorf("locking access groups: %w", err)
	}
	return nil
}

// syncProviderAccessGroup applies the installation's mapping to user, whose
// row the caller has locked after lockAccessGroups. It returns the updated
// account when the group changed, and the audit event. A failure rolls back
// only its own savepoint and leaves the account marked pending, so the
// sign-in or re-check around it still commits and the scheduled pass retries;
// it is returned for a caller that must not count the account as placed, and
// the transaction stays usable.
func syncProviderAccessGroup(ctx context.Context, tx pgx.Tx, user *models.User, in groupSyncInput) (*models.User, *auditEvent, error) {
	if user.Role != models.RoleUser {
		return nil, nil, nil
	}
	savepoint, err := tx.Begin(ctx)
	if err == nil {
		var updated *models.User
		var event *auditEvent
		updated, event, err = applyProviderAccessGroup(ctx, savepoint, user, in, time.Now())
		if err == nil {
			if err = savepoint.Commit(ctx); err == nil {
				return updated, event, nil
			}
		}
		_ = savepoint.Rollback(ctx)
	}
	slog.WarnContext(ctx, "provider access group sync failed; the scheduled pass retries it", "component", "auth",
		auditUserID, user.ID, auditInstallationID, in.InstallationID, "error", err)
	if _, markErr := tx.Exec(ctx, `UPDATE users SET access_group_assignment_pending = true WHERE id = $1`, user.ID); markErr != nil {
		slog.WarnContext(ctx, "could not mark the provider access group pending", "component", "auth", auditUserID, user.ID, "error", markErr)
	}
	return nil, nil, err
}

func applyProviderAccessGroup(ctx context.Context, tx pgx.Tx, user *models.User, in groupSyncInput, now time.Time) (*models.User, *auditEvent, error) {
	var pinned bool
	if err := tx.QueryRow(ctx, `SELECT access_group_pinned FROM users WHERE id = $1`, user.ID).Scan(&pinned); err != nil {
		return nil, nil, fmt.Errorf("reading the access group pin: %w", err)
	}
	if pinned {
		return nil, nil, nil
	}
	stored, err := readGroupMembership(ctx, tx, in.IdentityID)
	if err != nil {
		return nil, nil, err
	}
	membership, seenAt := stored.Membership, stored.SeenAt
	fresh := in.Fresh != nil && (in.FreshSeq == 0 || in.FreshSeq >= stored.Seq)
	if fresh {
		membership, seenAt = in.Fresh, &now
	}
	if fresh && membership.Source != "" {
		// Rules saved before the provider reported any groups are bound to
		// the first source it reports, so a later namespace change still
		// waits for an administrator. Taken before the share lock below.
		if _, err := tx.Exec(ctx, `UPDATE plugin_auth_group_mappings SET source = $2, revision = revision + 1, updated_at = NOW()
			WHERE plugin_installation_id = $1 AND source = '' AND state = 'on'`, in.InstallationID, membership.Source); err != nil {
			return nil, nil, fmt.Errorf("binding the group rules to the provider's group source: %w", err)
		}
	}
	m, err := loadGroupMapping(ctx, tx, in.InstallationID, true)
	if err != nil || m == nil {
		return nil, nil, err
	}
	var decision groupDecision
	switch {
	case !m.assigns() && in.CreatedInFallback:
		// The account was created in the fallback group of the mapping as
		// the sign-in read it. The rules stopped assigning since, and their
		// release may have finished before this account committed, so put
		// it where the release puts every account: the current fallback.
		decision = groupDecision{GroupID: m.FallbackGroupID, Reason: groupReasonReleased}
	case !m.assigns():
		return nil, nil, nil
	case in.Refused:
		decision = groupDecision{GroupID: m.FallbackGroupID, Reason: groupReasonRefused}
	default:
		if decision, err = decideRecorded(ctx, tx, m, in.InstallationID, membership, seenAt, fresh, now); err != nil {
			return nil, nil, err
		}
		if decision.Reason == groupReasonSourceChanged {
			// The provider now reads groups from another namespace, so its
			// ids can't be compared with the rules. Keep every group as it
			// is until an administrator confirms the new source. An account
			// the provider creates, or another provider's release hands over,
			// meanwhile gets the current fallback group.
			slog.WarnContext(ctx, "provider group source differs from the one the rules were written for; access groups are left as they are",
				"component", "auth", auditInstallationID, in.InstallationID, auditUserID, user.ID)
			if !in.Created && !in.HandedOver {
				return nil, nil, nil
			}
			decision.GroupID = m.FallbackGroupID
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE users SET access_group_assignment_pending = false
		WHERE id = $1 AND access_group_assignment_pending`, user.ID); err != nil {
		return nil, nil, fmt.Errorf("clearing the pending access group: %w", err)
	}
	if user.AccessGroupID != nil && *user.AccessGroupID == decision.GroupID {
		return nil, nil, nil
	}
	target := decision.GroupID
	if err := updateUser(ctx, tx, user.ID, models.UpdateUserInput{AccessGroupID: models.Optional[int64]{Set: true, Value: &target}}, nil); err != nil {
		return nil, nil, fmt.Errorf("applying the provider access group: %w", err)
	}
	updated, err := userByID(ctx, tx, user.ID)
	if err != nil {
		return nil, nil, err
	}
	var old any
	if user.AccessGroupID != nil {
		old = *user.AccessGroupID
	}
	return updated, &auditEvent{"access_group_changed", []any{
		auditUserID, user.ID, auditInstallationID, in.InstallationID, "old_access_group_id", old,
		"new_access_group_id", target, "rule_id", decision.RuleID, auditReason, decision.Reason, auditMethod, in.Method}}, nil
}

// decideRecorded is decideForMapping for the membership a sync applies, the
// fresh one in the answer or the one recorded on the identity.
func decideRecorded(ctx context.Context, tx pgx.Tx, m *groupMapping, installationID int, membership *GroupMembership, seenAt *time.Time, fresh bool, now time.Time) (groupDecision, error) {
	maxAge, err := absoluteSessionAge(ctx, tx)
	if err != nil {
		return groupDecision{}, err
	}
	currentSource := ""
	switch {
	case membership == nil:
	case fresh:
		currentSource = membership.Source
	case membership.Source != m.Source:
		if currentSource, err = providerCurrentSource(ctx, tx, installationID); err != nil {
			return groupDecision{}, err
		}
	}
	return decideForMapping(m, membership, seenAt, now, maxAge, currentSource), nil
}

// releaseProviderAccessGroup moves an account whose access group the
// installation's rules manage to the mapping's fallback group, when the
// account stops being managed: its identity there was unlinked, or the
// mapping is being released. Pinned accounts and admins keep their group.
// An account another installation's mapping assigns gets that mapping's
// group instead (placeElsewhere); when that placement fails, the account goes
// to the fallback group, and that mapping's sweep places it later (pending).
// The caller holds the access-group lock and the account row, and no mapping
// row.
func releaseProviderAccessGroup(ctx context.Context, tx pgx.Tx, user *models.User, installationID int, reason string) (*auditEvent, error) {
	if user == nil || user.Role != models.RoleUser {
		return nil, nil
	}
	// Only a mapping that manages accounts has anything to release or hand
	// over: unlinking an identity at a provider without rules leaves the
	// account to the rules that do place it. Read without a lock; the
	// caller holds no mapping row, and releaseToFallback locks it.
	m, err := loadGroupMapping(ctx, tx, installationID, false)
	if err != nil || m == nil || m.State == GroupMappingOff {
		return nil, err
	}
	placed, event, err := placeElsewhere(ctx, tx, user, installationID, reason)
	if err != nil && !errors.Is(err, errHandOverPending) {
		return nil, err
	}
	if placed && err == nil {
		return event, nil
	}
	return releaseToFallback(ctx, tx, user, installationID, reason)
}

// releaseToFallback is releaseProviderAccessGroup for an account no other
// mapping assigns.
func releaseToFallback(ctx context.Context, tx pgx.Tx, user *models.User, installationID int, reason string) (*auditEvent, error) {
	if user == nil || user.Role != models.RoleUser {
		return nil, nil
	}
	var pinned bool
	if err := tx.QueryRow(ctx, `SELECT access_group_pinned FROM users WHERE id = $1`, user.ID).Scan(&pinned); err != nil {
		return nil, fmt.Errorf("reading the access group pin: %w", err)
	}
	if pinned {
		return nil, nil
	}
	m, err := loadGroupMapping(ctx, tx, installationID, true)
	if err != nil || m == nil || m.State == GroupMappingOff {
		return nil, err
	}
	if user.AccessGroupID != nil && *user.AccessGroupID == m.FallbackGroupID {
		return nil, nil
	}
	target := m.FallbackGroupID
	if err := updateUser(ctx, tx, user.ID, models.UpdateUserInput{AccessGroupID: models.Optional[int64]{Set: true, Value: &target}}, nil); err != nil {
		return nil, fmt.Errorf("moving the account to the fallback access group: %w", err)
	}
	var old any
	if user.AccessGroupID != nil {
		old = *user.AccessGroupID
	}
	return &auditEvent{"access_group_changed", []any{
		auditUserID, user.ID, auditInstallationID, installationID, "old_access_group_id", old,
		"new_access_group_id", target, "rule_id", int64(0), auditReason, reason, auditMethod, reason}}, nil
}

// errHandOverPending is placeElsewhere's error when the other mapping's
// placement failed: the account still holds its group, marked pending so
// that mapping's sweep retries, and the transaction stays usable. A release
// must not count the account as released.
var errHandOverPending = errors.New("another provider's rules could not place the account")

// placeElsewhere applies the mapping that assigns the account through an
// identity at another installation than installationID
// (assigningIdentitiesSQL), when there is one, and reports whether there was
// one. When its placement fails the error wraps errHandOverPending.
// The caller holds the access-group lock and the account row, which every
// placement takes, so this reads any mapping turned on or placement committed
// before it; it takes that mapping's row, so the caller must hold none.
func placeElsewhere(ctx context.Context, tx pgx.Tx, user *models.User, installationID int, method string) (bool, *auditEvent, error) {
	in := groupSyncInput{Method: method, HandedOver: true}
	err := tx.QueryRow(ctx, assigningIdentitiesSQL("$1", "$2")+` ORDER BY oi.id LIMIT 1`, user.ID, installationID).
		Scan(&in.InstallationID, &in.IdentityID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, fmt.Errorf("finding another provider's rules for the account: %w", err)
	}
	_, event, err := syncProviderAccessGroup(ctx, tx, user, in)
	if err != nil {
		return true, nil, fmt.Errorf("%w: %w", errHandOverPending, err)
	}
	return true, event, nil
}

// groupManagedIdentitySQL is true for an identity i whose account takes its
// access group from i's installation's rules: an unpinned user account at an
// installation whose mapping is on.
const groupManagedIdentitySQL = `EXISTS (SELECT 1 FROM plugin_auth_group_mappings gm JOIN users gu ON gu.id = i.user_id
	WHERE gm.plugin_installation_id = i.plugin_installation_id AND gm.state = 'on'
		AND gu.role = 'user' AND NOT gu.access_group_pinned)`

// groupSweepCondition selects, over identities i joined to their accounts u,
// the accounts the sweep must place without asking the provider: a
// provider-managed account whose group change is pending; one not in the
// fallback group whose recorded membership is missing or older than the
// absolute session age (ageParam, in seconds); and one an interrupted
// release has not yet moved to the fallback group.
func groupSweepCondition(ageParam string) string {
	return `u.role = 'user' AND NOT u.access_group_pinned
	AND EXISTS (SELECT 1 FROM plugin_auth_group_mappings gm WHERE gm.plugin_installation_id = i.plugin_installation_id
		AND ((gm.state = 'on' AND u.access_group_assignment_pending)
			OR (u.access_group_id IS DISTINCT FROM gm.fallback_access_group_id
				AND (` + releasesSQL("gm") + `
					OR (gm.state = 'on' AND (i.group_membership_seen_at IS NULL
						OR i.group_membership_seen_at <= NOW() - make_interval(secs => ` + ageParam + `)))))))`
}

// sweepBatch bounds the accounts one sweep query reads.
const sweepBatch = 100

// SweepProviderAccessGroups places the accounts the scheduled pass must not
// leave to a provider answer: it finishes interrupted releases (moving their
// accounts to the fallback group and turning the mapping off), and applies
// the rules to provider-managed accounts whose change is pending or whose
// membership has aged past the absolute session age, which drops them to the
// fallback group. Each account is placed in its own short transaction.
func (r *AccountResolver) SweepProviderAccessGroups(ctx context.Context, counts map[string]int) error {
	absoluteAge, err := absoluteSessionAge(ctx, r.pool)
	if err != nil {
		return err
	}
	var after int64
	var failed []int
	for {
		rows, err := r.pool.Query(ctx, `SELECT i.id, i.plugin_installation_id, i.user_id
			FROM plugin_auth_identities i JOIN users u ON u.id = i.user_id
			WHERE i.id > $2 AND `+groupSweepCondition("$1")+` ORDER BY i.id LIMIT $3`,
			absoluteAge.Seconds(), after, sweepBatch)
		if err != nil {
			return fmt.Errorf("finding accounts to place: %w", err)
		}
		type target struct {
			identityID     int64
			installationID int
			userID         int
		}
		var batch []target
		for rows.Next() {
			var t target
			if err := rows.Scan(&t.identityID, &t.installationID, &t.userID); err != nil {
				rows.Close()
				return fmt.Errorf("scanning accounts to place: %w", err)
			}
			batch = append(batch, t)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("finding accounts to place: %w", err)
		}
		for _, t := range batch {
			after = t.identityID
			moved, err := r.placeAccount(ctx, t.installationID, t.identityID, t.userID)
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				slog.WarnContext(ctx, "placing a provider-managed account failed", "component", "auth",
					auditUserID, t.userID, auditInstallationID, t.installationID, "error", err)
				counts["group_sweep_failed"]++
				failed = append(failed, t.installationID)
				continue
			}
			if moved {
				counts["group_sweep_moved"]++
			}
		}
		if len(batch) < sweepBatch {
			break
		}
	}
	return r.finishReleases(ctx, failed)
}

// placeAccount applies one installation's mapping to one account, or its
// release while the mapping is releasing, in its own transaction. A failed
// placement (the rules' or a hand-over to another mapping) commits the
// pending mark and returns the error, so the release doesn't count the
// account and the sweep counts the failure.
func (r *AccountResolver) placeAccount(ctx context.Context, installationID int, identityID int64, userID int) (bool, error) {
	var event *auditEvent
	var placeErr error
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) (err error) {
		event, placeErr, err = placeAccountIn(ctx, tx, installationID, identityID, userID)
		return err
	})
	if err == nil {
		err = placeErr
	}
	if err != nil || event == nil {
		return false, err
	}
	r.accountPlaced(ctx, userID, event)
	return true, nil
}

// placeAccountIn is placeAccount in the caller's transaction. placeErr is a
// failed placement, whose pending mark the caller commits; after err it rolls
// back. Once committed, event goes to accountPlaced.
func placeAccountIn(ctx context.Context, tx pgx.Tx, installationID int, identityID int64, userID int) (event *auditEvent, placeErr, err error) {
	if err := lockAccessGroups(ctx, tx); err != nil {
		return nil, nil, err
	}
	user, err := lockUser(ctx, tx, userID)
	if err != nil {
		return nil, nil, err
	}
	// Before this mapping's row: placeElsewhere takes another one.
	placed, event, err := placeElsewhere(ctx, tx, user, installationID, "sweep")
	if errors.Is(err, errHandOverPending) {
		return nil, err, nil
	}
	if err != nil || placed {
		return event, nil, err
	}
	m, err := loadGroupMapping(ctx, tx, installationID, true)
	if err != nil || m == nil {
		return nil, nil, err
	}
	if m.releases() {
		event, err = releaseToFallback(ctx, tx, user, installationID, groupReasonReleased)
		return event, nil, err
	}
	_, event, placeErr = syncProviderAccessGroup(ctx, tx, user, groupSyncInput{InstallationID: installationID, IdentityID: identityID, Method: "sweep"})
	return event, placeErr, nil
}

// accountPlaced audits a committed placement and tells the account's sessions.
func (r *AccountResolver) accountPlaced(ctx context.Context, userID int, event *auditEvent) {
	auditAuthEvent(ctx, event.event, event.attrs...)
	if r.onScopeChanged != nil {
		r.onScopeChanged(ctx, []int{userID})
	}
}

// finishReleases turns off every mapping that releases (releasesSQL) none
// of whose provider-managed accounts is still outside its fallback group,
// other than accounts another mapping assigns, which the release hands to
// that mapping, once that mapping has placed them (not pending): a hand-over
// whose placement failed keeps the release open for every caller, not only
// the release or sweep that saw it fail. It skips the installations in except, whose release missed
// an account (a failed placement) that may be one of those.
// It takes the mapping rows first and decides only for those in a later
// statement, whose snapshot sees every placement that held a row (FOR
// SHARE) and a provider turned back on before it: an UPDATE that waited for
// those placements would decide from its older snapshot and could turn off
// rules that had just placed an account in a tier.
func (r *AccountResolver) finishReleases(ctx context.Context, except []int) error {
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT gm.plugin_installation_id FROM plugin_auth_group_mappings gm
			WHERE `+releasesSQL("gm")+` ORDER BY gm.plugin_installation_id FOR UPDATE OF gm`)
		if err != nil {
			return err
		}
		locked, err := pgx.CollectRows(rows, pgx.RowTo[int])
		locked = slices.DeleteFunc(locked, func(id int) bool { return slices.Contains(except, id) })
		if err != nil || len(locked) == 0 {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE plugin_auth_group_mappings gm
			SET state = 'off', revision = revision + 1, updated_at = NOW()
			WHERE gm.plugin_installation_id = ANY($1) AND `+releasesSQL("gm")+` AND NOT EXISTS (
				SELECT 1 FROM plugin_auth_identities i JOIN users u ON u.id = i.user_id
				WHERE i.plugin_installation_id = gm.plugin_installation_id
					AND u.role = 'user' AND NOT u.access_group_pinned
					AND u.access_group_id IS DISTINCT FROM gm.fallback_access_group_id
					AND (u.access_group_assignment_pending
						OR NOT EXISTS (`+assigningIdentitiesSQL("u.id", "gm.plugin_installation_id")+`)))`, locked)
		return err
	})
	if err != nil {
		return fmt.Errorf("finishing provider releases: %w", err)
	}
	return nil
}

// ReleaseGroupMapping turns an installation's mapping off and moves every
// account its rules placed to the fallback group now. Call it after the
// installation's sign-in binding or the installation itself is disabled
// (an uninstall disables it first), so a refused change moves nobody and a concurrent save, which needs an active
// provider, can't turn the rules back on. The mapping is 'releasing' while
// accounts move, so no sign-in or re-check assigns a tier meanwhile; a
// release a crash interrupts is resumed here or finished by the scheduled
// sweep. Pinned accounts keep their group. It does nothing while the
// installation is still an enabled primary provider (a write to a binding
// that was already off).
func (r *AccountResolver) ReleaseGroupMapping(ctx context.Context, installationID int) error {
	started, err := r.startRelease(ctx, installationID)
	if err != nil || !started {
		return err
	}
	if err := r.releaseAccounts(ctx, installationID); err != nil {
		return err
	}
	return r.finishReleases(ctx, nil)
}

// GroupMappingInUse reports whether the installation's mapping is on or
// releasing: whether accounts may still hold a tier its rules gave them,
// which an uninstall must release before the delete removes their
// identities.
func (r *AccountResolver) GroupMappingInUse(ctx context.Context, installationID int) (bool, error) {
	var inUse bool
	if err := r.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM plugin_auth_group_mappings
		WHERE plugin_installation_id = $1 AND state IN ('on', 'releasing'))`, installationID).Scan(&inUse); err != nil {
		return false, fmt.Errorf("reading the provider's group rules: %w", err)
	}
	return inUse, nil
}

// startRelease marks the mapping 'releasing' when it releases (releasesSQL;
// an already releasing mapping resumes after an interrupted release). It
// reports false when there is nothing to release.
func (r *AccountResolver) startRelease(ctx context.Context, installationID int) (bool, error) {
	tag, err := r.pool.Exec(ctx, `UPDATE plugin_auth_group_mappings m
		SET state = 'releasing', revision = m.revision + 1, updated_at = NOW()
		WHERE m.plugin_installation_id = $1 AND `+releasesSQL("m"), installationID)
	if err != nil {
		return false, fmt.Errorf("starting the provider release: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// releaseAccounts moves the accounts of a releasing mapping to its fallback
// group, one short transaction each. An account that fails doesn't stop the
// others; the error leaves the mapping releasing for a retry.
func (r *AccountResolver) releaseAccounts(ctx context.Context, installationID int) error {
	targets, err := r.linkedAccounts(ctx, installationID, "")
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

// linkedAccount is an unpinned user account linked to an installation.
type linkedAccount struct {
	identityID int64
	userID     int
}

// linkedAccounts lists the unpinned user accounts linked to the
// installation, narrowed by an extra SQL condition over i and u whose
// parameters start at $2.
func (r *AccountResolver) linkedAccounts(ctx context.Context, installationID int, extra string, args ...any) ([]linkedAccount, error) {
	query := `SELECT i.id, i.user_id FROM plugin_auth_identities i JOIN users u ON u.id = i.user_id
		WHERE i.plugin_installation_id = $1 AND u.role = 'user' AND NOT u.access_group_pinned`
	if extra != "" {
		query += " AND " + extra
	}
	rows, err := r.pool.Query(ctx, query+" ORDER BY i.id", append([]any{installationID}, args...)...)
	if err != nil {
		return nil, fmt.Errorf("finding the provider's accounts: %w", err)
	}
	targets, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (linkedAccount, error) {
		var t linkedAccount
		err := row.Scan(&t.identityID, &t.userID)
		return t, err
	})
	if err != nil {
		return nil, fmt.Errorf("finding the provider's accounts: %w", err)
	}
	return targets, nil
}

// requestGroupRecheck makes the next scheduled pass ask the provider about
// the identities of unpinned user accounts at installationID (every
// installation when 0), only those of userIDs when not nil, rather than at
// each account's own interval, and marks the accounts among them with a
// recorded membership there pending, so the sweep places them if nothing
// does after the commit. It runs in the transaction that hands the accounts
// to the rules, so both commit with the change. Only identities at an
// installation whose mapping is on count, unless turningOn: a save that
// turns the mapping on asks before it takes the mapping row, because a
// sign-in holds its identity row when it takes that row. Account rows are
// taken before identity rows, as a sign-in takes them.
func requestGroupRecheck(ctx context.Context, tx pgx.Tx, installationID int, userIDs []int, turningOn bool) error {
	if _, err := tx.Exec(ctx, `UPDATE users SET access_group_assignment_pending = true WHERE id IN (
		SELECT u.id FROM users u
		WHERE u.role = 'user' AND NOT u.access_group_pinned AND NOT u.access_group_assignment_pending
			AND ($2::int[] IS NULL OR u.id = ANY($2))
			AND EXISTS (SELECT 1 FROM plugin_auth_identities i
				WHERE i.user_id = u.id AND i.group_membership IS NOT NULL
					AND ($1::int = 0 OR i.plugin_installation_id = $1)
					AND ($3 OR EXISTS (SELECT 1 FROM plugin_auth_group_mappings gm
						WHERE gm.plugin_installation_id = i.plugin_installation_id AND gm.state = 'on')))
		ORDER BY u.id FOR NO KEY UPDATE)`, installationID, userIDs, turningOn); err != nil {
		return fmt.Errorf("marking the accounts' access groups pending: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE plugin_auth_identities SET last_checked_at = NULL WHERE id IN (
		SELECT i.id FROM plugin_auth_identities i JOIN users u ON u.id = i.user_id
		WHERE u.role = 'user' AND NOT u.access_group_pinned
			AND ($1::int = 0 OR i.plugin_installation_id = $1)
			AND ($2::int[] IS NULL OR i.user_id = ANY($2))
			AND ($3 OR EXISTS (SELECT 1 FROM plugin_auth_group_mappings gm
				WHERE gm.plugin_installation_id = i.plugin_installation_id AND gm.state = 'on'))
		ORDER BY i.id FOR UPDATE OF i)`, installationID, userIDs, turningOn); err != nil {
		return fmt.Errorf("requesting a provider re-check: %w", err)
	}
	return nil
}

// ReleaseGroupMapping is AccountResolver.ReleaseGroupMapping for callers that
// hold the re-check service.
func (r *ProviderRecheck) ReleaseGroupMapping(ctx context.Context, installationID int) error {
	if r == nil || r.resolver == nil {
		return nil
	}
	return r.resolver.ReleaseGroupMapping(ctx, installationID)
}

// GroupMappingInUse is AccountResolver.GroupMappingInUse for callers that
// hold the re-check service.
func (r *ProviderRecheck) GroupMappingInUse(ctx context.Context, installationID int) (bool, error) {
	if r == nil || r.resolver == nil {
		return false, nil
	}
	return r.resolver.GroupMappingInUse(ctx, installationID)
}
