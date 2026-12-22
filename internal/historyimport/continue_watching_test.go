package historyimport

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// fakeSeriesDrops is a SeriesDropStore over maps. Drops it imports are
// recorded in imported; deleted holds the ones taken back. activityAtWrite is
// playback that saves while a drop is written, seen only by later reads.
type fakeSeriesDrops struct {
	seriesOf        map[string]string // episode item ID -> series ID
	dropped         map[string]catalog.DroppedSeries
	activity        map[string]time.Time
	activityAtWrite map[string]time.Time
	resolveErr      error

	imported []importedDrop
	deleted  []importedDrop
}

type importedDrop struct {
	seriesID  string
	droppedAt time.Time
	observed  *time.Time
}

func (f *fakeSeriesDrops) EpisodeSeriesIDs(_ context.Context, episodeIDs []string) (map[string]string, error) {
	if f.resolveErr != nil {
		return nil, f.resolveErr
	}
	out := make(map[string]string)
	for _, id := range episodeIDs {
		if seriesID, ok := f.seriesOf[id]; ok {
			out[id] = seriesID
		}
	}
	return out, nil
}

func (f *fakeSeriesDrops) ListDropped(_ context.Context, _ int, _ string, seriesIDs []string) ([]catalog.DroppedSeries, error) {
	var out []catalog.DroppedSeries
	for _, id := range seriesIDs {
		if drop, ok := f.dropped[id]; ok {
			out = append(out, drop)
		}
	}
	return out, nil
}

func (f *fakeSeriesDrops) LatestActivity(_ context.Context, _ int, _ string, seriesIDs []string) (map[string]time.Time, error) {
	out := make(map[string]time.Time)
	for _, id := range seriesIDs {
		if at, ok := f.activity[id]; ok {
			out[id] = at
		}
	}
	return out, nil
}

func (f *fakeSeriesDrops) ImportDrop(_ context.Context, _ int, _ string, seriesID string, droppedAt time.Time, observed *time.Time) (bool, error) {
	f.imported = append(f.imported, importedDrop{seriesID: seriesID, droppedAt: droppedAt, observed: observed})
	if at, ok := f.activityAtWrite[seriesID]; ok {
		if f.activity == nil {
			f.activity = make(map[string]time.Time)
		}
		f.activity[seriesID] = at
	}
	return true, nil
}

func (f *fakeSeriesDrops) DeleteIfUnchanged(_ context.Context, _ int, _ string, seriesID string, observed time.Time) (bool, error) {
	f.deleted = append(f.deleted, importedDrop{seriesID: seriesID, droppedAt: observed})
	return true, nil
}

// importedIDs are the series whose imported drop was kept.
func (f *fakeSeriesDrops) importedIDs() []string {
	ids := make([]string, 0, len(f.imported))
	for _, drop := range f.imported {
		if !slices.ContainsFunc(f.deleted, func(d importedDrop) bool { return d.seriesID == drop.seriesID }) {
			ids = append(ids, drop.seriesID)
		}
	}
	slices.Sort(ids)
	return ids
}

// fakeNextUp surfaces one episode for each series in surfaced.
type fakeNextUp struct {
	surfaced map[string]bool
}

func (f *fakeNextUp) HasNextUpForImport(_ context.Context, _ int, _, seriesID string) (bool, error) {
	return f.surfaced[seriesID], nil
}

var reconcileNow = time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC)

func reconcileService(drops *fakeSeriesDrops, nextUp *fakeNextUp, matcherRepo *matcherRepoStub) *Service {
	if matcherRepo == nil {
		matcherRepo = &matcherRepoStub{}
	}
	return &Service{
		matcher: NewMatcher(matcherRepo), seriesDrops: drops, nextUp: nextUp,
		now: func() time.Time { return reconcileNow },
	}
}

// surfaceAll makes every series Silo knows show up in Next Up.
func surfaceAll(drops *fakeSeriesDrops) *fakeNextUp {
	surfaced := make(map[string]bool)
	for _, seriesID := range drops.seriesOf {
		surfaced[seriesID] = true
	}
	return &fakeNextUp{surfaced: surfaced}
}

// Playback that saves while the drop is written is newer than the last
// imported play, so the drop is taken back.
func TestReconcileContinueWatchingTakesBackADropRacedByPlayback(t *testing.T) {
	t.Parallel()

	played := time.Date(2026, 10, 1, 21, 0, 0, 0, time.UTC)
	drops := &fakeSeriesDrops{
		seriesOf:        map[string]string{"raced-1": "s-raced", "hidden-1": "s-hidden"},
		activityAtWrite: map[string]time.Time{"s-raced": reconcileNow.Add(-time.Millisecond)},
	}
	service := reconcileService(drops, surfaceAll(drops), nil)

	row := ContinueWatchingRow{SourceSeriesIDs: map[string]bool{}, IncludesNextUp: true, UnfinishedSourceSeries: map[string]bool{"src-raced": true, "src-hidden": true}}
	episodes := []importedEpisode{
		{itemID: "raced-1", sourceSeriesID: "src-raced", at: played},
		{itemID: "hidden-1", sourceSeriesID: "src-hidden", at: played},
	}
	dropped, err := service.reconcileContinueWatching(context.Background(), 7, "p", row, importedShowsOf(t, service.seriesDrops, episodes))
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if dropped != 1 || !slices.Equal(drops.importedIDs(), []string{"s-hidden"}) {
		t.Fatalf("kept %d %v, want only s-hidden", dropped, drops.importedIDs())
	}
	if len(drops.deleted) != 1 || drops.deleted[0].seriesID != "s-raced" || !drops.deleted[0].droppedAt.Equal(reconcileNow) {
		t.Fatalf("taken back = %+v, want s-raced fenced on its drop time", drops.deleted)
	}
}

func TestReconcileContinueWatchingKeepsTheProfilesOwnChoices(t *testing.T) {
	t.Parallel()

	imported := time.Date(2026, 10, 1, 21, 0, 0, 0, time.UTC)
	before := imported.Add(-time.Hour)
	after := imported.Add(time.Hour)
	drops := &fakeSeriesDrops{
		seriesOf: map[string]string{"a": "s-watched-here", "b": "s-dropped", "c": "s-redropped", "d": "s-ended", "e": "s-undone"},
		dropped: map[string]catalog.DroppedSeries{
			"s-dropped":   {SeriesID: "s-dropped", DroppedAt: before, Active: true},
			"s-redropped": {SeriesID: "s-redropped", DroppedAt: after, Active: true},
			// Ended before the imported play: the source's newer hide wins.
			"s-ended": {SeriesID: "s-ended", DroppedAt: before, Active: false},
			// Dropped and watched again after the imported play: the profile
			// already undid a newer drop, which stands.
			"s-undone": {SeriesID: "s-undone", DroppedAt: after, Active: false},
		},
		// Watched in Silo after the source's last play.
		activity: map[string]time.Time{"s-watched-here": after, "s-ended": imported},
	}
	service := reconcileService(drops, surfaceAll(drops), nil)

	row := ContinueWatchingRow{SourceSeriesIDs: map[string]bool{}, IncludesNextUp: true, UnfinishedSourceSeries: map[string]bool{}}
	var episodes []importedEpisode
	for _, id := range []string{"a", "b", "c", "d", "e"} {
		row.UnfinishedSourceSeries["src-"+id] = true
		episodes = append(episodes, importedEpisode{itemID: id, sourceSeriesID: "src-" + id, at: imported})
	}
	dropped, err := service.reconcileContinueWatching(context.Background(), 7, "profile-1", row, importedShowsOf(t, service.seriesDrops, episodes))
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if dropped != 1 || !slices.Equal(drops.importedIDs(), []string{"s-ended"}) {
		t.Fatalf("dropped %d %v, want only s-ended re-dropped", dropped, drops.importedIDs())
	}
	if got := drops.imported[0]; got.observed == nil || !got.observed.Equal(before) || !got.droppedAt.Equal(reconcileNow) {
		t.Fatalf("re-drop = %+v, want dated %v replacing the ended drop of %v", got, reconcileNow, before)
	}
}

// The source names its series, so their ids count against what a run may keep
// even though few of them exist.
func TestImportedShowsStopsAtTheRetainedBudget(t *testing.T) {
	ctx := withRunBudget(t.Context())
	runBudgetFrom(ctx).retained = maxRunRetainedBytes - 1<<20
	drops := &fakeSeriesDrops{seriesOf: map[string]string{"episode": "series"}}
	shows := newImportedShows()
	for i := range 100 {
		id := strconv.Itoa(i) + strings.Repeat("s", 64<<10)
		shows.add(ctx, drops, []importedEpisode{{itemID: "episode", sourceSeriesID: id}})
	}
	if exceededLimit(shows.failed) != "run_retained_bytes" || shows.links >= 100 {
		t.Fatalf("kept %d series links, failed = %v, want the retained-memory limit", shows.links, shows.failed)
	}
}
