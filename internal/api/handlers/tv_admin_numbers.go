package handlers

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// tvNumbersAuditTarget is the target a numbering's audit row names: it is of
// many channels, not of one.
const tvNumbersAuditTarget = "numbers"

// PlanAdminTVChannelNumbers works out what placing channels changes, and
// writes nothing.
func (h *TVAdminHandler) PlanAdminTVChannelNumbers(ctx context.Context, ids []string, place tv.NumberPlacement) (tv.NumberPlan, error) {
	return h.repo.PlanNumbers(ctx, ids, place)
}

// PlaceAdminTVChannels places channels, and has others make room, when that
// changes exactly what the plan revision names (tv.ErrNumbersChanged
// otherwise). All or nothing, one numbering at a time on all the servers.
func (h *TVAdminHandler) PlaceAdminTVChannels(ctx context.Context, ids []string, place tv.NumberPlacement, revision string) (tv.NumberPlan, error) {
	var plan tv.NumberPlan
	err := h.writeNumbers(ctx, func(repo *tv.Repository) ([]tv.NumberChange, error) {
		// Worked out twice: what a source gives its channels can change until
		// the sources of those channels are held.
		for held := false; ; held = true {
			var err error
			plan, err = repo.PlanNumbers(ctx, ids, place)
			if errors.Is(err, tv.ErrNotFound) {
				// One of them was there when the plan was shown.
				err = tv.ErrNumbersChanged
			}
			if err != nil {
				return nil, err
			}
			if plan.Revision != revision {
				return nil, tv.ErrNumbersChanged
			}
			if held {
				return plan.Changes, nil
			}
			if err := repo.HoldSourcesOfNumbers(ctx, plan.Changes); err != nil {
				return nil, err
			}
		}
	})
	return plan, err
}

// RestoreAdminTVChannelNumbers writes numbers as they are given, each to a
// channel that still has the number it is changed from: how a numbering is
// undone. It answers them with what each channel is called and whether it
// followed its source.
func (h *TVAdminHandler) RestoreAdminTVChannelNumbers(ctx context.Context, changes []tv.NumberChange) ([]tv.NumberChange, error) {
	var written []tv.NumberChange
	err := h.writeNumbers(ctx, func(repo *tv.Repository) ([]tv.NumberChange, error) {
		var err error
		written, err = repo.RestorableNumbers(ctx, changes)
		return written, err
	})
	return written, err
}

func (h *TVAdminHandler) writeNumbers(ctx context.Context, plan func(repo *tv.Repository) ([]tv.NumberChange, error)) error {
	var changes []tv.NumberChange
	err := h.write(ctx, func(repo *tv.Repository, tx pgx.Tx) ([]*auditmutation.Entry, error) {
		if err := repo.HoldNumbering(ctx); err != nil {
			return nil, err
		}
		var err error
		if changes, err = plan(repo); err != nil || len(changes) == 0 {
			return nil, err
		}
		if err := repo.WriteNumbers(ctx, changes); err != nil {
			return nil, err
		}
		moved := 0
		for _, c := range changes {
			if c.Moved {
				moved++
			}
		}
		return tvAuditEntries(auditmutation.RecordMutation(ctx, tx, auditmutation.ActionTVChannelsNumbered, auditmutation.TargetTVChannel,
			tvNumbersAuditTarget, http.StatusOK, auditmutation.Changes(nil, map[string]any{"changed": len(changes), "placed": moved})))
	})
	if err != nil || len(changes) == 0 {
		return err
	}
	slog.InfoContext(ctx, "TV channels numbered", "component", "tv", "changed", len(changes))
	ids := make([]string, len(changes))
	for i, c := range changes {
		ids[i] = c.ID
	}
	h.events.ChannelsChanged(ctx, ids...)
	return nil
}
