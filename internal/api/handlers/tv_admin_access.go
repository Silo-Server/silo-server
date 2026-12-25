package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// Live TV access: the allowances of access groups, accounts and profiles,
// who reaches a source or a collection, and why a profile sees a channel or
// not.

// tvAuditFieldAllowances is a subject's allowances, each as its target's
// key, on a tv_access row.
const tvAuditFieldAllowances = "allowances"

// SetAccessExplainer installs what the access explanation reads with: the
// projector, and how a profile's scope is resolved as a request of that
// profile would resolve it. Without it the explanation is unavailable.
func (h *TVAdminHandler) SetAccessExplainer(projector *tv.Projector, scopeOf func(ctx context.Context, userID int, profileID string) (access.Scope, error)) {
	h.explainer, h.scopeOf = projector, scopeOf
}

// AdminTVAllowances reads a subject's allowances; tv.ErrNotFound for a
// subject that does not exist.
func (h *TVAdminHandler) AdminTVAllowances(ctx context.Context, subject tv.AccessSubject) (tv.AllowanceSet, error) {
	return h.repo.AllowanceSet(ctx, subject)
}

// ReplaceAdminTVAllowances makes targets the subject's whole set of
// allowances. guard sees what the subject holds under its lock and may
// refuse the write. The write is audited, and the profiles it may change
// are told: the profile itself, each profile of the account, or, for an
// access group, every connection, each of which is told only if its own
// lineup moved.
func (h *TVAdminHandler) ReplaceAdminTVAllowances(ctx context.Context, subject tv.AccessSubject, targets []tv.AccessTarget, grantedByUserID int,
	guard func([]tv.Allowance) error) (tv.AllowanceSet, error) {
	var after tv.AllowanceSet
	changed := false
	lock := auditmutation.LockActors
	if subject.Kind != tv.AccessSubjectGroup {
		// The write locks the subject's account as well, itself or through
		// the rows that name it.
		lock = func(ctx context.Context, tx pgx.Tx) error {
			return auditmutation.LockAccountWithActors(ctx, tx, subject.UserID, auditmutation.AccountNoKeyUpdate)
		}
	}
	err := h.writeLocked(ctx, lock, func(repo *tv.Repository, tx pgx.Tx) ([]*auditmutation.Entry, error) {
		before, now, err := repo.ReplaceAllowanceSetIf(ctx, subject, targets, grantedByUserID, guard)
		if err != nil {
			return nil, err
		}
		after = now
		was, is := allowanceKeys(before.Allowances), allowanceKeys(now.Allowances)
		changed = !slices.Equal(was, is)
		entry, err := auditmutation.RecordMutation(ctx, tx, auditmutation.ActionTVAccessReplaced, auditmutation.TargetTVAccess, subject.ID(),
			http.StatusOK, auditmutation.Changes(map[string]any{tvAuditFieldAllowances: auditTargets(was)}, map[string]any{tvAuditFieldAllowances: auditTargets(is)}))
		if err != nil || entry == nil {
			return nil, err
		}
		return []*auditmutation.Entry{entry}, nil
	})
	if err != nil {
		return tv.AllowanceSet{}, err
	}
	if changed {
		slog.InfoContext(ctx, "Live TV allowances replaced", "component", "tv", "subject", string(subject.Kind), "allowances", len(after.Allowances))
		h.accessChanged(ctx, subject)
	}
	return after, nil
}

// accessChanged tells the connections of the profiles a change of
// subject's allowances may change.
func (h *TVAdminHandler) accessChanged(ctx context.Context, subject tv.AccessSubject) {
	switch subject.Kind {
	case tv.AccessSubjectProfile:
		h.events.ProfileAccessChanged(ctx, subject.UserID, subject.ProfileID)
	case tv.AccessSubjectUser:
		profiles, err := h.repo.AccountProfiles(ctx, subject.UserID)
		if err != nil {
			// Its lineups are then as stale as the cache allows.
			slog.WarnContext(ctx, "Live TV allowances: listing the account's profiles failed", "component", "tv", "error", err)
			h.events.AccessChanged(ctx)
			return
		}
		h.events.ProfilesAccessChanged(ctx, profiles)
	default:
		h.events.AccessChanged(ctx)
	}
}

// AccountAccessChanged tells the profiles of an account that what they may
// reach changed for a reason of the account's: its access group or its
// administrator role. An account that does not exist is no error.
func (h *TVAdminHandler) AccountAccessChanged(ctx context.Context, userID int) {
	if h == nil {
		return
	}
	h.accessChanged(ctx, tv.AccessSubject{Kind: tv.AccessSubjectUser, UserID: userID})
}

// GroupAccessChanged tells every connection that an access group's
// members or allowances changed (a group deleted, its members moved).
func (h *TVAdminHandler) GroupAccessChanged(ctx context.Context) {
	if h == nil {
		return
	}
	h.events.AccessChanged(ctx)
}

// AdminTVAccessReach answers who reaches a source's or a collection's
// channels, with the access mode in force.
func (h *TVAdminHandler) AdminTVAccessReach(ctx context.Context, sourceID, collectionID string, after *tv.AccessSubjectKey, limit int) (tv.AccessReach, error) {
	return h.repo.ReachOf(ctx, sourceID, collectionID, after, limit)
}

// ExplainAdminTVAccess explains a profile's access, and with channelID its
// access to that channel.
func (h *TVAdminHandler) ExplainAdminTVAccess(ctx context.Context, userID int, profileID, channelID string) (tv.AccessExplanation, error) {
	if h.explainer == nil || h.scopeOf == nil {
		return tv.AccessExplanation{}, errTVAccessExplainUnavailable
	}
	scope, err := h.scopeOf(ctx, userID, profileID)
	if errors.Is(err, access.ErrProfileNotFound) || auth.IsNotFound(err) {
		return tv.AccessExplanation{}, tv.ErrNotFound
	}
	if err != nil {
		return tv.AccessExplanation{}, err
	}
	return h.explainer.ExplainAccess(ctx, scope, channelID)
}

var errTVAccessExplainUnavailable = errors.New("tv: the access explanation is not wired")

func allowanceKeys(allowances []tv.Allowance) []string {
	keys := make([]string, len(allowances))
	for i, a := range allowances {
		keys[i] = a.Target.Key()
	}
	return keys
}

// auditTargets is how an audit row records targets: each key is a JSON
// array of the target's kind and members, recorded as that array.
func auditTargets(keys []string) []json.RawMessage {
	out := make([]json.RawMessage, len(keys))
	for i, key := range keys {
		out[i] = json.RawMessage(key)
	}
	return out
}
