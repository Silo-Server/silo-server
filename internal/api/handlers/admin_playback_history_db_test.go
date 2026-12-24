package handlers

import (
	"slices"
	"testing"
	"time"
)

// A season's play history lists the plays its page's episodes have, whatever
// episodes.season_id says, and never another season's.
func TestAdminPlaybackHistorySeasonFilterDB(t *testing.T) {
	pool := insightsTestPool(t)
	ctx := t.Context()
	h := &AdminHandler{pool: pool}
	for _, stmt := range []string{
		`INSERT INTO seasons (content_id, series_id, season_number, title) VALUES
			('stored-1', 'stored', 1, ''),
			-- Reads as the ID of season 2 of "bare", which has no row.
			('bare-S02', 'lookalike', 1, '')`,
		// "moved" went to a season with no row and kept its old season's link.
		`INSERT INTO episodes (content_id, series_id, season_id, season_number, episode_number, title) VALUES
			('linked', 'stored', 'stored-1', 1, 1, ''), ('unlinked', 'stored', NULL, 1, 2, ''),
			('moved', 'stored', 'stored-1', 2, 1, ''),
			('special', 'bare', NULL, 0, 1, ''), ('first', 'bare', NULL, 1, 1, ''), ('second', 'bare', NULL, 2, 1, ''),
			('other-show', 'lookalike', 'bare-S02', 1, 1, '')`,
		`INSERT INTO admin_playback_history
			(session_id, user_id, profile_id, media_item_id, media_file_id, play_method, started_at, ended_at, watched_seconds, completed)
			SELECT content_id, 1, 'p', content_id, 0, 'direct', now(), now(), 600, TRUE FROM episodes`,
	} {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	for seasonID, want := range map[string][]string{
		"stored-1":   {"linked", "unlinked"},
		"stored-S02": {"moved"},
		"bare-S00":   {"special"},
		"bare-S01":   {"first"},
		"bare-S02":   {"other-show"},
	} {
		// A cursor adds arguments after the season's.
		after := &AdminPlaybackHistoryPageKey{EndedAt: time.Now().Add(time.Hour), SessionID: "z"}
		page, err := h.ListAdminPlaybackHistoryPage(ctx, AdminPlaybackHistoryFilter{SeasonID: seasonID}, after, 10)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, item := range page.Items {
			got = append(got, item.MediaItemID)
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("season %s lists plays of %v, want %v", seasonID, got, want)
		}
	}
}
