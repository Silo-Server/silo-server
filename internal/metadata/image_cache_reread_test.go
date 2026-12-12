package metadata

import (
	"context"
	"fmt"
	"reflect"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

// An admin's refresh reads a title's local artwork files again, so the jobs it
// enqueues for them carry Reread: for the item, its extras, its seasons and its
// episodes, and for no remote source and no person's photo. A refresh without
// the mark (a scan, the scheduled or library refresh) sets none.
func TestExplicitRereadMarksLocalArtworkJobs(t *testing.T) {
	rereads := func(enqueuer *recordingImageCacheJobEnqueuer) map[string]bool {
		got := map[string]bool{}
		for _, in := range enqueuer.inputs {
			key := in.TargetType + " " + in.ImageType
			if in.SeasonNumber != nil {
				key = fmt.Sprintf("%s s%d", key, *in.SeasonNumber)
			}
			got[key] = in.Reread
		}
		return got
	}
	item := &models.MediaItem{
		ContentID:        "movie-reread",
		Type:             "movie",
		PosterSourcePath: "file:///media/Film/poster.jpg",
		LogoSourcePath:   "https://image.example/logo.png",
	}

	t.Run("item", func(t *testing.T) {
		for _, marked := range []bool{true, false} {
			service := &MetadataService{}
			enqueuer := &recordingImageCacheJobEnqueuer{}
			service.SetAutoCacheImages(true)
			service.SetImageCacheJobEnqueuer(enqueuer)
			ctx := context.Background()
			if marked {
				ctx = WithExplicitReread(ctx)
			}
			if err := service.enqueueItemImages(ctx, item, nil, nil); err != nil {
				t.Fatal(err)
			}
			want := map[string]bool{"item poster": marked, "item logo": false}
			if got := rereads(enqueuer); !reflect.DeepEqual(got, want) {
				t.Fatalf("marked=%v: Reread by job = %v, want %v", marked, got, want)
			}
		}
	})

	t.Run("seasons and episodes", func(t *testing.T) {
		const seriesID = "series-reread"
		for _, marked := range []bool{true, false} {
			service, _, _, _ := newSeasonEpisodeServiceForTest(seriesID)
			enqueuer := &recordingImageCacheJobEnqueuer{}
			service.SetAutoCacheImages(true)
			service.SetImageCacheJobEnqueuer(enqueuer)
			ctx := context.Background()
			if marked {
				ctx = WithExplicitReread(ctx)
			}
			_, err := service.persistSeasonsAndEpisodes(ctx,
				&models.MediaItem{ContentID: seriesID, Type: "series", TvdbID: "123"},
				map[string]string{"tvdb": "123"}, "en", "en",
				[]SeasonResult{{SeasonNumber: 1, Title: "Season 1", PosterPath: "file:///media/Show/season01-poster.jpg"}},
				[]EpisodeResult{{
					ProviderIDs: map[string]string{"tvdb": "ep-1"}, SeasonNumber: 1, EpisodeNumber: 1,
					Title: "Pilot", StillPath: "file:///media/Show/Season 1/Show S01E01-thumb.jpg",
				}},
				MergeFillEmpty,
			)
			if err != nil {
				t.Fatal(err)
			}
			want := map[string]bool{"season poster s1": marked, "episode still s1": marked}
			if got := rereads(enqueuer); !reflect.DeepEqual(got, want) {
				t.Fatalf("marked=%v: Reread by job = %v, want %v", marked, got, want)
			}
		}
	})

	t.Run("extras and a person's photo", func(t *testing.T) {
		for _, tc := range []struct {
			kind string
			want bool
		}{{"item backdrop", true}, {"person", false}} {
			service := &MetadataService{}
			enqueuer := &recordingImageCacheJobEnqueuer{}
			service.SetAutoCacheImages(true)
			service.SetImageCacheJobEnqueuer(enqueuer)
			err := service.enqueueImageCacheJobs(WithExplicitReread(context.Background()), tc.kind, "movie-reread", []EnqueueImageCacheJobInput{{
				TargetType: ImageCacheTargetItemBackdrop, TargetContentID: "7", SeriesID: "movie-reread",
				SourcePath: "file:///media/Film/fanart.jpg", ImageType: ImageCacheImageBackdrop,
			}})
			if err != nil {
				t.Fatal(err)
			}
			if len(enqueuer.inputs) != 1 || enqueuer.inputs[0].Reread != tc.want {
				t.Fatalf("%s: queued %+v, want Reread %v", tc.kind, enqueuer.inputs, tc.want)
			}
		}
	})
}
