package handlers

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/access/review"
	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/tv"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// ErrTVLiveAccessInactive refuses a live access setting while access is still
// decided by allowances.
var ErrTVLiveAccessInactive = errors.New("tv: live access settings are not in use on this server")

// SetLiveAccess makes live access settings decide: they can be written, and
// every write that changes who has which channels is reviewed. facts answers
// from memory.
func (h *TVAdminHandler) SetLiveAccess(facts func(ctx context.Context) tv.AccessFacts) {
	h.accessFacts = facts
}

// AdminTVLiveAccessActive reports whether live access settings decide.
func (h *TVAdminHandler) AdminTVLiveAccessActive() bool { return h.accessFacts != nil }

// ReviewLiveAccess is ctx for an administrator's write that can change who
// has which channels. The write then fails with a *tv.AccessReviewError unless
// it changes nobody's access or token is its review's; with preview it always
// does, and stores nothing. While settings don't decide it is ctx itself.
func (h *TVAdminHandler) ReviewLiveAccess(ctx context.Context, token string, preview bool) context.Context {
	if h == nil || h.accessFacts == nil {
		return ctx
	}
	return review.WithGuard(ctx, &liveAccessGuard{repo: h.repo, facts: h.accessFacts(ctx), token: token, preview: preview})
}

// liveAccessGuard reviews one write for what it does to live access.
type liveAccessGuard struct {
	repo    *tv.Repository
	facts   tv.AccessFacts
	token   string
	preview bool
	// running is set while it reviews a write: one within it, a profile's
	// update in a profile set's, is part of that.
	running bool
}

func (g *liveAccessGuard) Lock(ctx context.Context, tx pgx.Tx) error {
	return g.repo.WithTx(tx).LockLiveAccess(ctx)
}

func (g *liveAccessGuard) Run(ctx context.Context, tx pgx.Tx, write func() error) error {
	if g.running {
		return write()
	}
	g.running = true
	defer func() { g.running = false }()
	return g.repo.WithTx(tx).Reviewed(ctx, g.facts, g.token, g.preview, write)
}

// AdminTVLiveAccessSetting reads a subject's setting, with who has which
// channels at that moment.
func (h *TVAdminHandler) AdminTVLiveAccessSetting(ctx context.Context, subject tv.AccessSubject) (tv.AccessSetting, *tv.AccessState, error) {
	return h.repo.LiveAccessSettingIn(ctx, subject, h.liveAccessFacts(ctx))
}

func (h *TVAdminHandler) liveAccessFacts(ctx context.Context) tv.AccessFacts {
	if h.accessFacts == nil {
		return tv.AccessFacts{LiveOffered: true}
	}
	return h.accessFacts(ctx)
}

// ReplaceAdminTVLiveAccessSetting makes in the subject's setting, as it was
// reviewed (ReviewLiveAccess). guard sees the setting under its lock. The write
// is audited and the connections it may change are told.
func (h *TVAdminHandler) ReplaceAdminTVLiveAccessSetting(ctx context.Context, subject tv.AccessSubject, in tv.AccessSettingWrite, byUserID int,
	guard func(tv.AccessSetting) error) (tv.AccessSetting, *tv.AccessState, error) {
	if h.accessFacts == nil {
		return tv.AccessSetting{}, nil, ErrTVLiveAccessInactive
	}
	lock := auditmutation.LockActors
	if subject.Kind != tv.AccessSubjectGroup {
		lock = func(ctx context.Context, tx pgx.Tx) error {
			// As every writer of the account's profiles begins, so a
			// household's edit and this take them in one order.
			if err := pgstore.LockAccountForImport(ctx, tx, subject.UserID); err != nil {
				return err
			}
			return auditmutation.LockAccountWithActors(ctx, tx, subject.UserID, auditmutation.AccountNoKeyUpdate)
		}
	}
	var after tv.AccessSetting
	var state *tv.AccessState
	changed := false
	err := h.writeLocked(ctx, lock, func(repo *tv.Repository, tx pgx.Tx) ([]*auditmutation.Entry, error) {
		before, now, err := repo.ReplaceLiveAccessSetting(ctx, subject, in, byUserID, guard)
		if err != nil {
			return nil, err
		}
		after = now
		if state, err = repo.LoadAccessState(ctx, h.liveAccessFacts(ctx)); err != nil {
			return nil, err
		}
		if changed = before.Version() != now.Version(); !changed {
			return nil, nil
		}
		entry, err := auditmutation.RecordMutation(ctx, tx, auditmutation.ActionTVAccessReplaced, auditmutation.TargetTVAccess, subject.ID(),
			http.StatusOK, auditmutation.Changes(auditAccessSetting(before), auditAccessSetting(now)))
		if err != nil || entry == nil {
			return nil, err
		}
		return []*auditmutation.Entry{entry}, nil
	})
	if err != nil {
		return tv.AccessSetting{}, nil, err
	}
	if changed {
		slog.InfoContext(ctx, "Live access changed", "component", "tv", "subject", string(subject.Kind), "mode", string(after.Mode), "targets", len(after.Targets))
		h.accessChanged(ctx, subject)
	}
	return after, state, nil
}

// auditAccessSetting is how an audit row records a setting.
func auditAccessSetting(s tv.AccessSetting) map[string]any {
	mode := string(s.Mode)
	if s.Follows {
		mode = "group"
	}
	targets := make([]map[string]any, len(s.Targets))
	for i, t := range s.Targets {
		target := map[string]any{"kind": string(t.Kind)}
		for name, value := range map[string]string{"source_id": t.SourceID, "group": t.Group, "collection_id": t.CollectionID, "channel_id": t.ChannelID} {
			if value != "" {
				target[name] = value
			}
		}
		if t.Strict {
			target["strict"] = true
		}
		targets[i] = target
	}
	return map[string]any{"mode": mode, "targets": targets}
}

func (g *liveAccessGuard) RunSourceDelete(ctx context.Context, tx pgx.Tx, sourceID string, write func() error) error {
	return g.repo.WithTx(tx).ReviewedSourceDelete(ctx, g.facts, g.token, g.preview, sourceID, write)
}

// AdminTVLiveAccess is who has which channels now.
func (h *TVAdminHandler) AdminTVLiveAccess(ctx context.Context) (*tv.AccessState, error) {
	return h.repo.AccessSnapshot(ctx, h.liveAccessFacts(ctx))
}

// AllowAdminTVCollectionChannels answers for channels that wait in a
// collection, as it was reviewed.
func (h *TVAdminHandler) AllowAdminTVCollectionChannels(ctx context.Context, collectionID string, channelIDs []string) error {
	if h.accessFacts == nil {
		return ErrTVLiveAccessInactive
	}
	err := h.write(ctx, func(repo *tv.Repository, tx pgx.Tx) ([]*auditmutation.Entry, error) {
		if err := repo.AllowCollectionChannels(ctx, collectionID, channelIDs); err != nil {
			return nil, err
		}
		entry, err := auditmutation.RecordMutation(ctx, tx, auditmutation.ActionTVAccessReplaced, auditmutation.TargetTVAccess, "collection/"+collectionID,
			http.StatusOK, auditmutation.Changes(nil, map[string]any{"allowed_channel_ids": channelIDs}))
		if err != nil || entry == nil {
			return nil, err
		}
		return []*auditmutation.Entry{entry}, nil
	})
	if err == nil {
		h.events.CollectionsChanged(ctx, collectionID)
	}
	return err
}

// AdminTVUpgradeNotice is what the upgrade to live access settings changed,
// nil for nothing to tell.
func (h *TVAdminHandler) AdminTVUpgradeNotice(ctx context.Context) (*tv.UpgradeNotice, error) {
	return h.repo.UpgradeNotice(ctx)
}

// DismissAdminTVUpgradeNotice puts it away for every administrator.
func (h *TVAdminHandler) DismissAdminTVUpgradeNotice(ctx context.Context) error {
	return h.repo.DismissUpgradeNotice(ctx)
}
