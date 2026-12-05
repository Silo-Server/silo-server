package handlers

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// oneSeriesDrops resolves every dismissed item to one series and records the
// drop.
type oneSeriesDrops struct{ dropped string }

func (*oneSeriesDrops) ResolveDropSeries(context.Context, string) (string, bool, error) {
	return "series:x", true, nil
}
func (d *oneSeriesDrops) Drop(_ context.Context, _ int, profileID, seriesID string) error {
	d.dropped = profileID + "/" + seriesID
	return nil
}
func (*oneSeriesDrops) Undrop(context.Context, int, string, string) error { return nil }

// filterRecorder records the filter a dropped series was checked with.
type filterRecorder struct{ filter *catalog.AccessFilter }

func (r *filterRecorder) EnsureAccessible(_ context.Context, _ string, filter catalog.AccessFilter) error {
	r.filter = &filter
	return nil
}

// A drop an administrator makes for another account's profile is checked
// against that profile's filter, carried on the command, and never against
// the request's own viewer.
func TestDismissalDropUsesTheCommandsAccess(t *testing.T) {
	drops, seen := &oneSeriesDrops{}, &filterRecorder{}
	h := NewHomeDismissalHandler(nil)
	h.SetSeriesDrops(drops, seen)
	target := catalog.AccessFilter{UserID: 7, ProfileID: "kid", AllowedLibraryIDs: []int{3}}
	err := h.DismissHomeItem(context.Background(), HomeDismissalCommand{
		UserID: 7, ProfileID: "kid", Surface: userstore.HomeSurfaceNextUp, ItemID: "episode:x-1x1", SeriesID: "series:x", Access: &target,
	})
	if err != nil || drops.dropped != "kid/series:x" {
		t.Fatalf("DismissHomeItem = %v, dropped %q", err, drops.dropped)
	}
	if f := seen.filter; f == nil || f.UserID != 7 || f.ProfileID != "kid" || !slices.Equal(f.AllowedLibraryIDs, []int{3}) {
		t.Fatalf("drop checked with %+v, want the command's filter", seen.filter)
	}
}

// dismissalStore serves a profile's stored dismissals and progress; every
// other user store method is left unimplemented.
type dismissalStore struct {
	userstore.UserStore
	dismissals map[string][]userstore.HomeItemDismissal
	progress   map[string]userstore.WatchProgress
}

func (s dismissalStore) ListHomeDismissals(_ context.Context, _ string, surface string) ([]userstore.HomeItemDismissal, error) {
	return s.dismissals[surface], nil
}

func (s dismissalStore) ListProgressByMediaItems(_ context.Context, _ string, ids []string) (map[string]userstore.WatchProgress, error) {
	out := map[string]userstore.WatchProgress{}
	for _, id := range ids {
		if p, ok := s.progress[id]; ok {
			out[id] = p
		}
	}
	return out, nil
}

type dismissalStoreProvider struct{ store dismissalStore }

func (p dismissalStoreProvider) ForUser(context.Context, int) (userstore.UserStore, error) {
	return p.store, nil
}
func (dismissalStoreProvider) Close() error { return nil }

// listedDrops is oneSeriesDrops that also lists the profile's drops.
type listedDrops struct {
	oneSeriesDrops
	drops []catalog.DroppedSeries
}

func (d *listedDrops) ListDropped(context.Context, int, string, []string) ([]catalog.DroppedSeries, error) {
	return d.drops, nil
}

// The list holds what the home rows hide now: a Continue Watching
// dismissal only while the progress still has the stamp it was dismissed
// at, every Next Up dismissal, and only active drops; newest first.
func TestListHomeDismissalsKeepsOnlyActiveOnes(t *testing.T) {
	stamp := func(s string) *string { return &s }
	series := "series:x"
	store := dismissalStore{
		dismissals: map[string][]userstore.HomeItemDismissal{
			userstore.HomeSurfaceContinueWatching: {
				{Surface: userstore.HomeSurfaceContinueWatching, MediaItemID: "movie:held", ProgressUpdatedAt: stamp("2026-03-01T10:00:00Z"), DismissedAt: "2026-03-02T00:00:00Z"},
				{Surface: userstore.HomeSurfaceContinueWatching, MediaItemID: "movie:replayed", ProgressUpdatedAt: stamp("2026-03-01T10:00:00Z"), DismissedAt: "2026-03-03T00:00:00Z"},
				{Surface: userstore.HomeSurfaceContinueWatching, MediaItemID: "movie:cleared", ProgressUpdatedAt: stamp("2026-03-01T10:00:00Z"), DismissedAt: "2026-03-04T00:00:00Z"},
			},
			userstore.HomeSurfaceNextUp: {
				{Surface: userstore.HomeSurfaceNextUp, MediaItemID: "episode:x-1x2", SeriesID: &series, DismissedAt: "2026-01-01T00:00:00Z"},
			},
		},
		progress: map[string]userstore.WatchProgress{
			"movie:held":     {MediaItemID: "movie:held", UpdatedAt: "2026-03-01T10:00:00Z"},
			"movie:replayed": {MediaItemID: "movie:replayed", UpdatedAt: "2026-03-05T10:00:00Z"},
		},
	}
	drops := &listedDrops{drops: []catalog.DroppedSeries{
		{SeriesID: "series:dropped", DroppedAt: time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC), Active: true},
		{SeriesID: "series:rewatched", DroppedAt: time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)},
	}}
	h := NewHomeDismissalHandler(dismissalStoreProvider{store})
	h.SetSeriesDrops(drops, nil)

	got, err := h.ListHomeDismissals(context.Background(), 7, "kid")
	if err != nil {
		t.Fatal(err)
	}
	var rows []string
	for _, v := range got {
		rows = append(rows, fmt.Sprint(v.Surface, " ", v.ItemID, " ", v.SeriesID, " ", v.DroppedSeries, " ", v.DismissedAt.Format(time.DateOnly), " ", v.ProgressUpdatedAt != nil))
	}
	want := []string{
		"continue_watching movie:held  false 2026-03-02 true",
		"next_up series:dropped series:dropped true 2026-02-01 false",
		"next_up episode:x-1x2 series:x false 2026-01-01 false",
	}
	if !slices.Equal(rows, want) {
		t.Fatalf("dismissals:\n got %q\nwant %q", rows, want)
	}
}
