package handlers

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

const wrappedHidden = "hidden"

// Invitation grants a single automatic prompt per profile, edition and year.
// Only the acting-admin route may request the server edition.
func (s *WrappedService) Invitation(ctx context.Context, viewer PersonalListViewer, year int, tz, action string, server bool) (string, error) {
	return s.invitationAt(ctx, viewer, year, tz, action, server, time.Now().UTC())
}

func (s *WrappedService) invitationAt(ctx context.Context, viewer PersonalListViewer, year int, tz, action string, server bool, now time.Time) (string, error) {
	win, err := wrappedYear(now, year, tz)
	if err != nil || (action != "claim" && action != "dismiss") {
		return wrappedHidden, ErrInvalidInsightsQuery
	}
	local := now.In(win.Loc)
	december := local.Month() == time.December && local.Day() >= 17 && year == local.Year()
	january := local.Month() == time.January && local.Day() <= 16 && year == local.Year()-1
	if (!december && !january) || viewer.UserID <= 0 || viewer.ProfileID == "" || s.Stores == nil || s.Pool == nil {
		return wrappedHidden, nil
	}
	if now.Before(win.To) {
		win.To = now
	}

	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	store, err := s.Stores.ForUser(ctx, viewer.UserID)
	if err != nil {
		return wrappedHidden, err
	}
	progress, ok := store.(userstore.OnboardingProgressStore)
	if !ok || (!server && !userstore.HasCatalogSQLState(store)) {
		return wrappedHidden, nil
	}
	// The yearly tour shares the onboarding store's atomic first write.
	// The first-run tour uses a different ID and stays untouched.
	scope := "wrapped.personal."
	if server {
		scope = "wrapped.server."
	}
	state := userstore.OnboardingState{
		ProfileID: viewer.ProfileID, TourID: scope + strconv.Itoa(year),
		UpdatedAt: now.UTC().Format(time.RFC3339Nano),
	}
	for range 2 {
		current, err := progress.ReadOnboardingProgress(ctx, state.ProfileID, state.TourID)
		if err != nil || current.SkippedAt != "" || current.CompletedAt != "" {
			return wrappedHidden, err
		}
		if action == "claim" {
			eligible, err := s.invitationEligible(ctx, viewer, win, server)
			if err != nil || !eligible {
				return wrappedHidden, err
			}
			if current.Revision != 0 {
				return "reminder", nil
			}
			state.LastStep = "invited"
		} else {
			state.SkippedAt = state.UpdatedAt
		}

		_, err = progress.SaveOnboardingProgress(ctx, state, current.Revision)
		if errors.Is(err, userstore.ErrOnboardingRevision) {
			// Another device won the first claim. A simultaneous dismissal
			// must still hide the reminder, so retry it against that claim.
			if action == "dismiss" && current.Revision == 0 {
				continue
			}
			return wrappedHidden, nil
		}
		if err != nil || action == "dismiss" {
			return wrappedHidden, err
		}
		return "prompt", nil
	}
	return wrappedHidden, nil
}

func (s *WrappedService) invitationEligible(ctx context.Context, viewer PersonalListViewer, win resolvedInsightsWindow, server bool) (bool, error) {
	var eligible bool
	watch := adminPlaybackWatchTimeSQL("h")
	if server {
		// Insights includes every account and session type, even plays
		// removed from personal history.
		err := s.Pool.QueryRow(ctx, `
			SELECT EXISTS (SELECT 1 FROM admin_playback_history h
			    WHERE h.started_at >= $1 AND h.started_at < $2 AND (`+watch+`) > 0)`,
			win.From, win.To).Scan(&eligible)
		return eligible, err
	}
	args := []any{viewer.UserID, viewer.ProfileID, win.From, win.To, insightsMinPlaySeconds}
	visible := wrappedVisibleSessionsSQL(viewer.Access, &args)
	// Probe the most recent session by ID before aggregating the whole
	// year. NOT MATERIALIZED lets the first branch use the primary key.
	// OFFSET 0 keeps the fallback from scanning all accounts in item order.
	err := s.Pool.QueryRow(ctx, `
		WITH recent AS (
			SELECT session_id FROM admin_playback_history
			WHERE user_id = $1 AND profile_id = $2
			  AND ended_at >= $3 AND started_at >= $3 AND started_at < $4
			ORDER BY ended_at DESC LIMIT 1
		), sessions AS NOT MATERIALIZED (
			SELECT h.session_id, COALESCE(ep.content_id, h.media_item_id) AS media_item_id, h.completed, `+watch+` AS seconds
			`+visible+`
			  AND h.ended_at >= $3 AND h.started_at >= $3 AND h.started_at < $4
		)
		SELECT CASE WHEN EXISTS (
			SELECT 1 FROM sessions WHERE session_id = (SELECT session_id FROM recent)
			  AND seconds > 0 AND (completed OR seconds >= $5)
		) THEN true ELSE EXISTS (
			SELECT 1 FROM (SELECT * FROM sessions WHERE seconds > 0 OFFSET 0) all_visible
			GROUP BY media_item_id HAVING BOOL_OR(completed) OR SUM(seconds) >= $5
		) END`, append([]any{pgx.QueryExecModeCacheDescribe}, args...)...).Scan(&eligible)
	return eligible, err
}
