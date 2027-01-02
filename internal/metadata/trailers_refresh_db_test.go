package metadata

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// TestRefreshKeepsVideosOtherLibrariesAllowDB refreshes the Kids library of a
// movie that Movies may hold too. Videos are stored once per item, so the
// refresh may replace only what its own providers returned, and must keep the
// kinds Movies allows. The movie starts with a trailer from each of two
// providers; a refresh asks the providers named by the videos it finds, or only
// tmdb when it finds none.
func TestRefreshKeepsVideosOtherLibrariesAllowDB(t *testing.T) {
	const kids, movies = 1, 2
	pool := chainBuiltinTestPool(t)
	ctx := context.Background()
	repo := catalog.NewVideoRepository(pool)
	video := func(provider, key string, kind models.ExtraKind) RemoteVideo {
		return RemoteVideo{Provider: provider, ProviderKey: key, Kind: kind, Site: "youtube", SiteKey: key}
	}
	other := video("tvdb", "other", models.ExtraKindTrailer)
	stored := []RemoteVideo{other, video("tmdb", "old", models.ExtraKindTrailer)}
	clip := []RemoteVideo{video("tmdb", "clip", models.ExtraKindClip)}
	trailerAndClip := append([]RemoteVideo{video("tmdb", "new", models.ExtraKindTrailer)}, clip...)
	sameVideo := []RemoteVideo{{Provider: "tmdb", ProviderKey: "copy", Kind: models.ExtraKindTrailer, Site: "youtube", SiteKey: "other"}}
	trailers, clips := []string{"trailer"}, []string{"clip"}

	for i, tc := range []struct {
		name       string
		mode       RefreshMode
		kidsKinds  []string
		movieKinds []string
		inMovies   bool
		locked     bool
		found      []RemoteVideo
		thenMovies []RemoteVideo // when set, Movies is refreshed next and finds these
		want       []string      // stored provider keys in display order
	}{
		{"manual, another provider's trailer", ModeManualRefresh, clips, trailers, true, false, clip, nil, []string{"other", "clip"}},
		{"scheduled, another provider's trailer", ModeScheduledRefresh, clips, trailers, true, false, clip, nil, []string{"other", "clip"}},
		{"manual, Kids has videos off", ModeManualRefresh, nil, trailers, true, false, trailerAndClip, nil, []string{"other", "new"}},
		{"manual, no videos found", ModeManualRefresh, nil, trailers, true, false, nil, nil, []string{"other", "old"}},
		{"scheduled, no videos found", ModeScheduledRefresh, nil, trailers, true, false, nil, nil, []string{"other", "old"}},
		{"another provider has the same video", ModeManualRefresh, trailers, trailers, true, false, sameVideo, nil, []string{"other"}},
		{"the first provider then drops the shared video", ModeManualRefresh, trailers, trailers, true, false, sameVideo,
			[]RemoteVideo{video("tvdb", "next", models.ExtraKindTrailer)}, []string{"copy", "next"}},
		{"two providers list the same video, one has nothing else", ModeManualRefresh, trailers, trailers, true, false,
			[]RemoteVideo{video("tmdb", "new", models.ExtraKindTrailer), {Provider: "tvdb", ProviderKey: "copy", Kind: models.ExtraKindTrailer, Site: "youtube", SiteKey: "new"}}, nil, []string{"new"}},
		{"two providers list the same video, then one drops it", ModeManualRefresh, trailers, trailers, true, false,
			append([]RemoteVideo{other}, sameVideo...), []RemoteVideo{video("tvdb", "next", models.ExtraKindTrailer)}, []string{"next", "copy"}},
		{"kind no library allows any more", ModeManualRefresh, clips, clips, true, false, clip, nil, []string{"clip"}},
		{"videos off in every library", ModeManualRefresh, nil, nil, true, false, nil, nil, nil},
		{"locked videos", ModeManualRefresh, clips, trailers, true, true, clip, nil, []string{"other", "old"}},
		{"identify", ModeIdentify, clips, trailers, true, false, clip, nil, []string{"clip"}},
		{"only library", ModeManualRefresh, clips, trailers, false, false, clip, nil, []string{"clip"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			contentID := fmt.Sprintf("%d%02d", time.Now().UnixNano(), i)
			if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title, genres) VALUES ($1, 'movie', 'Title', '{}')`, contentID); err != nil {
				t.Fatalf("seed item: %v", err)
			}
			t.Cleanup(func() {
				if _, err := pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, contentID); err != nil {
					t.Errorf("delete item: %v", err)
				}
			})
			if err := repo.ReplaceByContentID(ctx, contentID, itemVideosFromRemote(contentID, stored)); err != nil {
				t.Fatalf("seed videos: %v", err)
			}

			h := newTestHarness()
			seedMovieIdentity(t, h, contentID, "100", "")
			if tc.locked {
				h.itemRepo.items[contentID].LockedFields = []int{int(FieldVideos)}
			}
			h.service.videoRepo = repo
			h.service.folderRepo = &fakeMetadataFolderRepo{folders: map[int]*models.MediaFolder{
				kids:   {ID: kids, Enabled: true, TrailerKinds: tc.kidsKinds},
				movies: {ID: movies, Enabled: true, TrailerKinds: tc.movieKinds},
			}}
			libraries := []int{kids}
			if tc.inMovies {
				libraries = append(libraries, movies)
			}
			for _, id := range libraries {
				if err := h.libraryRepo.Upsert(ctx, contentID, id, time.Now()); err != nil {
					t.Fatalf("seed library: %v", err)
				}
			}

			refresh := func(library int, mode RefreshMode, found []RemoteVideo) {
				t.Helper()
				slugs := videoProviders(found)
				if len(slugs) == 0 {
					slugs = []string{"tmdb"}
				}
				var chain []Provider
				for _, slug := range slugs {
					chain = append(chain, &searchMetadataProvider{slug: slug, metadataResult: &MetadataResult{
						HasMetadata: true, Title: "Title", Year: 2006, ProviderIDs: map[string]string{"tmdb": "100"},
						Videos: slices.DeleteFunc(slices.Clone(found), func(v RemoteVideo) bool { return v.Provider != slug }),
					}})
				}
				if _, err := h.service.ProcessWithProviders(ctx, ProcessRequest{
					ContentID: contentID, FolderID: strconv.Itoa(library), Language: "en", Mode: mode,
					ProviderIDs: map[string]string{"tmdb": "100"},
				}, chain); err != nil {
					t.Fatalf("ProcessWithProviders: %v", err)
				}
			}
			refresh(kids, tc.mode, tc.found)
			if tc.thenMovies != nil {
				refresh(movies, tc.mode, tc.thenMovies)
			}
			rows, err := repo.GetByContentID(ctx, contentID, catalog.AccessFilter{})
			if err != nil {
				t.Fatalf("read videos: %v", err)
			}
			var got []string
			for _, row := range rows {
				got = append(got, row.ProviderKey)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("stored videos = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestCorrectedMatchDropsPreviousFilmsVideosDB corrects a movie in two libraries
// through the one whose language is not the movie's own, which stores no videos.
// Refreshing the other library then keeps the videos of providers that return
// none, so the correction itself must have removed the wrong film's.
func TestCorrectedMatchDropsPreviousFilmsVideosDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	ctx := context.Background()
	contentID := strconv.FormatInt(time.Now().UnixNano(), 10)
	if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title, genres) VALUES ($1, 'movie', 'Title', '{}')`, contentID); err != nil {
		t.Fatalf("seed item: %v", err)
	}
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, contentID); err != nil {
			t.Errorf("delete item: %v", err)
		}
	})
	video := func(provider, key string) RemoteVideo {
		return RemoteVideo{Provider: provider, ProviderKey: key, Kind: models.ExtraKindTrailer, Site: "youtube", SiteKey: key}
	}
	repo := catalog.NewVideoRepository(pool)
	if err := repo.ReplaceByContentID(ctx, contentID, itemVideosFromRemote(contentID, []RemoteVideo{video("tvdb", "wrong film")})); err != nil {
		t.Fatalf("seed videos: %v", err)
	}

	h := newTestHarness()
	seedMovieIdentity(t, h, contentID, "100", "")
	h.itemRepo.items[contentID].DefaultMetadataLanguage = "en"
	h.service.videoRepo = repo
	h.service.folderRepo = &fakeMetadataFolderRepo{folders: map[int]*models.MediaFolder{
		1: {ID: 1, Enabled: true, TrailerKinds: []string{"trailer"}},
		2: {ID: 2, Enabled: true, TrailerKinds: []string{"trailer"}},
	}}
	for id := 1; id <= 2; id++ {
		if err := h.libraryRepo.Upsert(ctx, contentID, id, time.Now()); err != nil {
			t.Fatalf("seed library: %v", err)
		}
	}
	for _, step := range []struct {
		library, language string
		mode              RefreshMode
	}{{"1", "fr", ModeIdentify}, {"2", "en", ModeManualRefresh}} {
		if _, err := h.service.ProcessWithProviders(ctx, ProcessRequest{
			ContentID: contentID, FolderID: step.library, Language: step.language, Mode: step.mode,
			ProviderIDs: map[string]string{"tmdb": "200"},
		}, []Provider{&searchMetadataProvider{slug: "tmdb", metadataResult: &MetadataResult{
			HasMetadata: true, Title: "Right Film", Year: 2007, ProviderIDs: map[string]string{"tmdb": "200"},
			Videos: []RemoteVideo{video("tmdb", "right film")},
		}}}); err != nil {
			t.Fatalf("refresh library %s: %v", step.library, err)
		}
	}

	rows, err := repo.GetByContentID(ctx, contentID, catalog.AccessFilter{})
	if err != nil {
		t.Fatalf("read videos: %v", err)
	}
	if len(rows) != 1 || rows[0].ProviderKey != "right film" {
		t.Errorf("stored videos = %+v, want only the right film's", rows)
	}
}
