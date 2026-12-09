package metadata

import (
	"context"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

type variantRecordingResolver struct {
	url      string
	variants []string
}

func (r *variantRecordingResolver) ResolveImageURL(_ context.Context, _, variant string) string {
	r.variants = append(r.variants, variant)
	return r.url
}

func TestImageCacheProcessorSelectsProviderVariantByImageType(t *testing.T) {
	cases := []struct {
		name      string
		job       *models.MetadataImageCacheJob
		wantHint  string
		imageType ImageType
	}{
		{
			name: "person profile headshot",
			job: &models.MetadataImageCacheJob{
				ID:                1,
				TargetType:        ImageCacheTargetPerson,
				TargetContentID:   "7",
				ImageType:         ImageCacheImageProfile,
				SourcePath:        "tmdb://profile/headshot.jpg",
				ProviderID:        "tmdb",
				ProviderContentID: "7",
				ContentType:       "people",
			},
			wantHint:  "large",
			imageType: ImageProfile,
		},
		{
			name: "episode still",
			job: &models.MetadataImageCacheJob{
				ID:                2,
				TargetType:        ImageCacheTargetEpisode,
				TargetContentID:   "ep-1",
				ImageType:         ImageCacheImageStill,
				SourcePath:        "tmdb://still/ep1.jpg",
				ProviderID:        "tmdb",
				ProviderContentID: "1396",
				ContentType:       "series",
			},
			wantHint:  "full",
			imageType: ImageStill,
		},
		{
			name: "movie poster",
			job: &models.MetadataImageCacheJob{
				ID:                3,
				TargetType:        ImageCacheTargetItem,
				TargetContentID:   "movie-1",
				ImageType:         ImageCacheImagePoster,
				SourcePath:        "tmdb://poster/movie.jpg",
				ProviderID:        "tmdb",
				ProviderContentID: "550",
				ContentType:       "movies",
			},
			wantHint:  "original",
			imageType: ImagePoster,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resolver := &variantRecordingResolver{url: "https://image.tmdb.org/t/p/resolved/img.jpg"}
			jobs := &fakeImageCacheJobs{}
			cacher := &fakeImageCacher{result: &CacheImageResult{BasePath: "tmdb/x/y", Ext: ".webp"}}
			processor := NewImageCacheProcessorWithTargets(jobs, cacher, resolver, ImageCacheProcessorTargets{
				Items:    &fakeItemArtworkUpdater{updated: true},
				Episodes: &fakeEpisodeStillUpdater{updated: true},
				People:   &fakePersonPhotoUpdater{updated: true},
			})
			res := processor.processOne(t.Context(), tc.job)
			if res.outcome != "succeeded" {
				t.Fatalf("outcome = %q, want succeeded", res.outcome)
			}
			if len(resolver.variants) != 1 || resolver.variants[0] != tc.wantHint {
				t.Fatalf("ResolveImageURL variants = %v, want [%q]", resolver.variants, tc.wantHint)
			}
		})
	}
}

func TestPersonRefreshCachePhotoRequestsLargeVariant(t *testing.T) {
	resolver := &variantRecordingResolver{url: "https://image.tmdb.org/t/p/h632/actor.jpg"}
	cacher := &fakeImageCacher{result: &CacheImageResult{BasePath: "tmdb/people/42/poster", Ext: ".webp"}}
	svc := &PersonRefreshService{
		imageCacher:   cacher,
		imageResolver: resolver,
	}
	_, _, err := svc.cachePersonPhoto(
		t.Context(),
		models.Person{ID: 42, TmdbID: "42"},
		PersonDetailResult{PhotoPath: "tmdb://profile/actor.jpg"},
		"tmdb",
	)
	if err != nil {
		t.Fatalf("cachePersonPhoto: %v", err)
	}
	if len(resolver.variants) != 1 || resolver.variants[0] != "large" {
		t.Fatalf("ResolveImageURL variants = %v, want [large]", resolver.variants)
	}
}
