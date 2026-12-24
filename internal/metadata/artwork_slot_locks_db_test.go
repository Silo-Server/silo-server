package metadata

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
)

// An admin locks one image at a time: a refresh keeps each locked slot on the
// item, season or episode that holds the lock and replaces every other one. A
// FieldImages lock on the movie or series still keeps all of them.
func TestRefreshKeepsLockedArtworkSlotsDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	f := newIdentifyLockFixture(pool)
	f.service.SetAutoCacheImages(true)
	nonce := strconv.FormatInt(time.Now().UnixNano()%100_000_000, 10)
	const (
		kept     = "kept"
		replaced = "replaced"
	)
	manual := func(slot string) string { return "tmdb://manual-" + slot + ".jpg" }
	provider := func(slot string) string { return "tmdb://provider-" + slot + ".jpg" }
	outcome := func(t *testing.T, slot, source string) string {
		t.Helper()
		switch source {
		case manual(slot):
			return kept
		case provider(slot):
			return replaced
		}
		t.Fatalf("%s source = %q, want the manual or the provider image", slot, source)
		return ""
	}

	for i, tc := range []struct {
		name                       string
		itemLocks                  []int
		season1Locks, episodeLocks []int
		want                       map[string]string
	}{
		{
			name:      "a poster lock keeps only the poster",
			itemLocks: []int{int(FieldPoster)},
			want:      map[string]string{"poster": kept, "backdrop": replaced, "logo": replaced, "season1": replaced, "season2": replaced, "still1": replaced, "still2": replaced},
		},
		{
			name:         "season and episode locks keep only their own row's slot",
			season1Locks: []int{int(FieldPoster)},
			episodeLocks: []int{int(FieldStill)},
			want:         map[string]string{"poster": replaced, "backdrop": replaced, "logo": replaced, "season1": kept, "season2": replaced, "still1": kept, "still2": replaced},
		},
		{
			name:      "the images lock keeps every slot",
			itemLocks: []int{int(FieldImages)},
			want:      map[string]string{"poster": kept, "backdrop": kept, "logo": kept, "season1": kept, "season2": kept, "still1": kept, "still2": kept},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			seriesID := "series-slot-lock-" + nonce + "-" + strconv.Itoa(i)
			t.Cleanup(func() {
				_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, seriesID)
			})
			seedSlotLockSeries(t, pool, f, seriesID, manual, tc.itemLocks, tc.season1Locks, tc.episodeLocks)
			enqueuer := &recordingImageCacheJobEnqueuer{}
			f.service.SetImageCacheJobEnqueuer(enqueuer)
			_, err := f.service.mergeAndPersist(ctx, ProcessRequest{ContentID: seriesID, Mode: ModeManualRefresh, Language: "en"},
				&MetadataResult{HasMetadata: true, Title: "Show", ProviderIDs: map[string]string{"tmdb": seriesID}},
				[]RemoteImage{
					{Type: ImagePoster, URL: provider("poster"), ProviderID: "tmdb", Rating: 5, Language: "en"},
					{Type: ImageBackdrop, URL: provider("backdrop"), ProviderID: "tmdb", Rating: 5},
					{Type: ImageLogo, URL: provider("logo"), ProviderID: "tmdb", Rating: 5, Language: "en"},
				},
				[]SeasonResult{
					{SeasonNumber: 1, Title: "Season", PosterPath: provider("season1")},
					{SeasonNumber: 2, Title: "Season", PosterPath: provider("season2")},
				},
				[]EpisodeResult{
					{SeasonNumber: 1, EpisodeNumber: 1, Title: "Episode", StillPath: provider("still1")},
					{SeasonNumber: 1, EpisodeNumber: 2, Title: "Episode", StillPath: provider("still2")},
				},
				"series")
			if err != nil {
				t.Fatal(err)
			}

			got := map[string]string{}
			for slot, source := range readSlotSources(t, f, seriesID) {
				got[slot] = outcome(t, slot, source)
			}
			for slot, want := range tc.want {
				if got[slot] != want {
					t.Errorf("%s %s, want %s", slot, got[slot], want)
				}
				// A queued copy of the provider image would be wasted on a
				// slot that keeps its own.
				for _, job := range enqueuer.inputs {
					if want == kept && job.SourcePath == provider(slot) {
						t.Errorf("%s keeps its image but the provider's was queued for caching", slot)
					}
				}
			}
		})
	}
}

// seedSlotLockSeries stores seriesID with two seasons and two episodes, every
// image a cached copy of manual(slot), and the locks given on the series,
// season 1 and episode 1.
func seedSlotLockSeries(t *testing.T, pool *pgxpool.Pool, f *identifyLockFixture, seriesID string, manual func(string) string, itemLocks, season1Locks, episodeLocks []int) {
	t.Helper()
	ctx := context.Background()
	cached := func(slot string) string { return "tmdb/series/" + seriesID + "/" + slot + "/manual/original.webp" }
	if err := f.items.Upsert(ctx, &models.MediaItem{
		ContentID: seriesID, Type: "series", Title: "Show", Status: "matched", TmdbID: seriesID,
		DefaultMetadataLanguage: "en",
		PosterPath:              cached("poster"), PosterSourcePath: manual("poster"),
		BackdropPath: cached("backdrop"), BackdropSourcePath: manual("backdrop"),
		LogoPath: cached("logo"), LogoSourcePath: manual("logo"),
		Studios: []string{}, Networks: []string{}, Countries: []string{}, Genres: []string{},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE media_items SET locked_fields = $2 WHERE content_id = $1`, seriesID, nonNilInts(itemLocks)); err != nil {
		t.Fatal(err)
	}
	for number := 1; number <= 2; number++ {
		slot := "season" + strconv.Itoa(number)
		season := &models.Season{
			ContentID: seriesID + "-s" + strconv.Itoa(number), SeriesID: seriesID, SeasonNumber: number,
			Title: "Season", DefaultMetadataLanguage: "en", MetadataSource: "provider",
			PosterPath: cached(slot), PosterSourcePath: manual(slot),
		}
		if err := f.seasons.Upsert(ctx, season); err != nil {
			t.Fatal(err)
		}
		still := "still" + strconv.Itoa(number)
		if err := f.episodes.Upsert(ctx, &models.Episode{
			ContentID: seriesID + "-s1e" + strconv.Itoa(number), SeriesID: seriesID, SeasonID: seriesID + "-s1",
			SeasonNumber: 1, EpisodeNumber: number, Title: "Episode", DefaultMetadataLanguage: "en", MetadataSource: "provider",
			StillPath: cached(still), StillSourcePath: manual(still),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(ctx, `UPDATE seasons SET locked_fields = $2 WHERE content_id = $1`, seriesID+"-s1", nonNilInts(season1Locks)); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE episodes SET locked_fields = $2 WHERE content_id = $1`, seriesID+"-s1e1", nonNilInts(episodeLocks)); err != nil {
		t.Fatal(err)
	}
}

// readSlotSources returns the source each image of seedSlotLockSeries' series
// shows, by slot.
func readSlotSources(t *testing.T, f *identifyLockFixture, seriesID string) map[string]string {
	t.Helper()
	ctx := context.Background()
	item, err := f.items.GetByID(ctx, seriesID)
	if err != nil {
		t.Fatal(err)
	}
	sources := map[string]string{"poster": item.PosterSourcePath, "backdrop": item.BackdropSourcePath, "logo": item.LogoSourcePath}
	for number := 1; number <= 2; number++ {
		season, err := f.seasons.GetBySeriesAndNumber(ctx, seriesID, number)
		if err != nil {
			t.Fatal(err)
		}
		sources["season"+strconv.Itoa(number)] = season.PosterSourcePath
		episode, err := f.episodes.GetBySeriesAndNumber(ctx, seriesID, 1, number)
		if err != nil {
			t.Fatal(err)
		}
		sources["still"+strconv.Itoa(number)] = episode.StillSourcePath
	}
	return sources
}

func nonNilInts(values []int) []int {
	if values == nil {
		return []int{}
	}
	return values
}

// A refresh in another language chooses no artwork for the item, so it must
// not store the artwork it read: a poster another write stored meanwhile would
// revert (#6046), and a retry after a provider ID conflict would put this
// item's artwork on the title that owns the ID.
func TestRefreshInAnotherLanguageKeepsStoredArtworkDB(t *testing.T) {
	f := newIdentifyLockFixture(chainBuiltinTestPool(t))
	nonce := strconv.FormatInt(time.Now().UnixNano()%1_000_000_000, 10)
	store := func(t *testing.T, contentID, artwork string) {
		t.Helper()
		item := &models.MediaItem{ContentID: contentID, Type: "movie", Title: "Film", Status: "matched", DefaultMetadataLanguage: "en"}
		for _, slot := range itemArtworkFields(item) {
			*slot.path, *slot.source = artwork+"-path", artwork+"-source"
			if slot.thumbhash != nil {
				*slot.thumbhash = artwork + "-thumbhash"
			}
		}
		if err := f.items.Upsert(t.Context(), item); err != nil {
			t.Fatal(err)
		}
	}

	for _, tc := range []struct {
		name     string
		conflict bool
	}{
		{name: "artwork replaced after the read"},
		{name: "retry on the title that owns the ID", conflict: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			refreshed := "movie-keep-art-" + nonce + "-" + strconv.FormatBool(tc.conflict)
			owner, tvdbID, tmdbID := refreshed+"-owner", "81"+nonce, "82"+nonce
			t.Cleanup(func() {
				_, _ = f.pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = ANY($1)`, []string{refreshed, owner})
			})
			want := refreshed
			if tc.conflict {
				// Stored first, since the older item survives the merge.
				want = owner
				store(t, owner, "kept")
				if err := f.providerIDs.ReplaceByContentID(ctx, owner, map[string]string{"tmdb": tmdbID}); err != nil {
					t.Fatal(err)
				}
			}
			store(t, refreshed, "read")
			if err := f.providerIDs.ReplaceByContentID(ctx, refreshed, map[string]string{"tvdb": tvdbID}); err != nil {
				t.Fatal(err)
			}

			// The other write commits right before the refresh locks the item to
			// write it. Any later and it would wait for the refresh to commit.
			var once sync.Once
			refresher := newIdentifyLockFixture(smallPool(t, 4, queryHook(func(sql string, _ []any) {
				if !tc.conflict && strings.Contains(sql, "FROM media_items ") && strings.Contains(sql, "FOR NO KEY UPDATE") {
					once.Do(func() { store(t, refreshed, "kept") })
				}
			})))
			result, err := refresher.service.mergeAndPersist(ctx, ProcessRequest{ContentID: refreshed, Mode: ModeManualRefresh, Language: "fr"},
				&MetadataResult{HasMetadata: true, Title: "Le film", ProviderIDs: map[string]string{"tvdb": tvdbID, "tmdb": tmdbID}}, nil, nil, nil, "movie")
			if err != nil {
				t.Fatal(err)
			}
			if result.ContentID != want {
				t.Fatalf("refresh wrote %s, want %s", result.ContentID, want)
			}
			got, err := f.items.GetByID(ctx, want)
			if err != nil {
				t.Fatal(err)
			}
			for _, slot := range itemArtworkFields(got) {
				if *slot.path != "kept-path" || *slot.source != "kept-source" || (slot.thumbhash != nil && *slot.thumbhash != "kept-thumbhash") {
					t.Errorf("%v = %q from %q, want the stored artwork", slot.imageType, *slot.path, *slot.source)
				}
			}
		})
	}
}
