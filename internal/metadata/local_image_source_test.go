package metadata

import (
	"context"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

func TestApplyBestImagesPrefersTextPostersByLanguage(t *testing.T) {
	includesText := true
	textless := false
	tests := []struct {
		name          string
		preferredLang string
		fallbackLang  string
		images        []RemoteImage
		wantPoster    string
	}{
		{
			name:          "with a fallback language, textless beats a poster in another language",
			preferredLang: "sv",
			fallbackLang:  "en",
			images: []RemoteImage{
				{ProviderID: "tmdb", URL: "japanese", Type: ImagePoster, Rating: 10, IncludesText: &includesText},
				{ProviderID: "tmdb", URL: "textless", Type: ImagePoster, Rating: 5},
			},
			wantPoster: "textless",
		},
		{
			name:          "the fallback language beats English",
			preferredLang: "sv",
			fallbackLang:  "fr",
			images: []RemoteImage{
				{ProviderID: "tmdb", URL: "english", Type: ImagePoster, Language: "en", Rating: 9},
				{ProviderID: "tmdb", URL: "french", Type: ImagePoster, Language: "fr", Rating: 6},
			},
			wantPoster: "french",
		},
		{
			name:          "explicit text flag beats a higher rated English-tagged textless poster",
			preferredLang: "en",
			images: []RemoteImage{
				{ProviderID: "tvdb", URL: "textless-english", Type: ImagePoster, Language: "en", Rating: 10, IncludesText: &textless},
				{ProviderID: "tvdb", URL: "english-with-text", Type: ImagePoster, Language: "en", Rating: 6, IncludesText: &includesText},
			},
			wantPoster: "english-with-text",
		},
		{
			name:          "preferred language beats higher rated English poster",
			preferredLang: "fr",
			images: []RemoteImage{
				{ProviderID: "tmdb", URL: "french", Type: ImagePoster, Language: "fr", Rating: 6},
				{ProviderID: "tmdb", URL: "english", Type: ImagePoster, Language: "en", Rating: 9},
			},
			wantPoster: "french",
		},
		{
			name:          "English beats higher rated other language when preferred is unavailable",
			preferredLang: "fr",
			images: []RemoteImage{
				{ProviderID: "tmdb", URL: "english", Type: ImagePoster, Language: "en", Rating: 6},
				{ProviderID: "tmdb", URL: "german", Type: ImagePoster, Language: "de", Rating: 9},
			},
			wantPoster: "english",
		},
		{
			name:          "textless remains the final fallback",
			preferredLang: "en",
			images: []RemoteImage{
				{ProviderID: "tmdb", URL: "textless-low", Type: ImagePoster, Rating: 4},
				{ProviderID: "tmdb", URL: "textless-high", Type: ImagePoster, Rating: 8},
			},
			wantPoster: "textless-high",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			item := &models.MediaItem{}
			applyBestImages(item, tt.images, MergeFillEmpty, tt.preferredLang, tt.fallbackLang)
			if item.PosterPath != tt.wantPoster {
				t.Fatalf("PosterPath = %q, want %q", item.PosterPath, tt.wantPoster)
			}
		})
	}
}

// TMDB artwork carries only the base language, so a library set to a regional
// tag must still pick it over the fallback language, English and textless art.
func TestApplyBestImagesRegionalLanguageUsesBaseArtwork(t *testing.T) {
	textless := false
	candidates := func(imageType ImageType) []RemoteImage {
		return []RemoteImage{
			{ProviderID: "tmdb", URL: "english", Type: imageType, Language: "en", Rating: 9},
			{ProviderID: "tmdb", URL: "french", Type: imageType, Language: "fr", Rating: 9},
			{ProviderID: "tmdb", URL: "neutral", Type: imageType, Rating: 10},
			{ProviderID: "tmdb", URL: "portuguese", Type: imageType, Language: "pt", Rating: 5},
		}
	}
	for _, language := range []string{"pt-BR", "pt-PT", "pt"} {
		for _, fallback := range []string{"", "en", "fr"} {
			t.Run(language+" with fallback "+fallback, func(t *testing.T) {
				check := func(extra []RemoteImage, wantPoster, wantLogo string) {
					t.Helper()
					images := append(candidates(ImagePoster), candidates(ImageLogo)...)
					item := &models.MediaItem{}
					applyBestImages(item, append(images, extra...), MergeFillEmpty, language, fallback)
					if item.PosterPath != wantPoster || item.LogoPath != wantLogo {
						t.Errorf("poster, logo = %q, %q, want %q, %q", item.PosterPath, item.LogoPath, wantPoster, wantLogo)
					}
				}
				// A poster tagged with the language but without text is not a
				// titled poster.
				check([]RemoteImage{
					{ProviderID: "tmdb", URL: "portuguese-textless", Type: ImagePoster, Language: "pt", Rating: 10, IncludesText: &textless},
				}, "portuguese", "portuguese")
				if language != "pt" {
					check([]RemoteImage{
						{ProviderID: "tmdb", URL: "regional", Type: ImagePoster, Language: language, Rating: 1},
						{ProviderID: "tmdb", URL: "regional", Type: ImageLogo, Language: language, Rating: 1},
					}, "regional", "regional")
				}
			})
		}
	}
}

func TestApplyBestImagesLogoCandidates(t *testing.T) {
	tests := []struct {
		name          string
		preferredLang string
		images        []RemoteImage
		wantLogo      string
	}{
		{
			name:          "preferred language beats higher rated English logo",
			preferredLang: "fr",
			images: []RemoteImage{
				{ProviderID: "tmdb", URL: "french", Type: ImageLogo, Language: "fr", Rating: 6},
				{ProviderID: "tmdb", URL: "english", Type: ImageLogo, Language: "en", Rating: 9},
			},
			wantLogo: "french",
		},
		{
			name:          "English is the cross-language fallback",
			preferredLang: "fr",
			images: []RemoteImage{
				{ProviderID: "tmdb", URL: "english", Type: ImageLogo, Language: "en", Rating: 6},
				{ProviderID: "tmdb", URL: "neutral", Type: ImageLogo, Rating: 10},
			},
			wantLogo: "english",
		},
		{
			name:          "language-neutral beats unrelated language",
			preferredLang: "en",
			images: []RemoteImage{
				{ProviderID: "tmdb", URL: "german", Type: ImageLogo, Language: "de", Rating: 10},
				{ProviderID: "tmdb", URL: "neutral", Type: ImageLogo, Rating: 6},
			},
			wantLogo: "neutral",
		},
		{
			name:          "TVDB clear art cannot beat a lower-priority TMDB wordmark",
			preferredLang: "en",
			images: []RemoteImage{
				{ProviderID: "tvdb", URL: tvdbClearArtURL, Type: ImageLogo, Language: "en", Rating: 10},
				{ProviderID: "tmdb", URL: "tmdb://wordmark.png", Type: ImageLogo, Language: "en", Rating: 6},
			},
			wantLogo: "tmdb://wordmark.png",
		},
		{
			name:          "TVDB ClearLogo is a wordmark and keeps provider-chain priority",
			preferredLang: "en",
			images: []RemoteImage{
				{ProviderID: "tvdb", URL: tvdbClearLogoURL, Type: ImageLogo, Language: "en", Rating: 10},
				{ProviderID: "tmdb", URL: "tmdb://wordmark.png", Type: ImageLogo, Language: "en", Rating: 6},
			},
			wantLogo: tvdbClearLogoURL,
		},
		{
			name:          "local sidecar remains authoritative",
			preferredLang: "en",
			images: []RemoteImage{
				{ProviderID: "nfo", URL: "file:///media/shows/Example/logo.png", Type: ImageLogo},
				{ProviderID: "tmdb", URL: "tmdb://wordmark.png", Type: ImageLogo, Language: "en", Rating: 10},
			},
			wantLogo: "file:///media/shows/Example/logo.png",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			item := &models.MediaItem{}
			applyBestImages(item, tt.images, MergeFillEmpty, tt.preferredLang, "")
			if item.LogoPath != tt.wantLogo {
				t.Fatalf("LogoPath = %q, want %q", item.LogoPath, tt.wantLogo)
			}
		})
	}
}

// TVDB serves series ClearArt and ClearLogo from these path shapes. TVDB
// plugins before v1.4.0 reported the ClearArt as ImageLogo.
const (
	tvdbClearArtURL  = "tvdb://banners/v4/series/81189/clearart/611b4e0dd75a6.png"
	tvdbClearLogoURL = "tvdb://banners/v4/series/81189/clearlogo/611b4df33bac5.png"
)

func TestMergeAndPersistLockedImagesKeepPendingArtworkSources(t *testing.T) {
	h := newTestHarness()
	ctx := context.Background()
	const posterSource = "file:///media/tv/Show/poster.jpg"

	if err := h.itemRepo.Upsert(ctx, &models.MediaItem{
		ContentID:               "series-locked-art",
		Type:                    "series",
		Title:                   "Example Show",
		Year:                    2024,
		Status:                  "matched",
		DefaultMetadataLanguage: "en",
		PosterSourcePath:        posterSource,
		LogoPath:                "artwork/series-locked-art/logo.png",
		LogoSourcePath:          "tmdb://logo.png",
		LockedFields:            []int{int(FieldImages)},
		Studios:                 []string{},
		Networks:                []string{},
		Countries:               []string{},
		Genres:                  []string{},
	}); err != nil {
		t.Fatalf("upsert existing item: %v", err)
	}
	providerRepo := newFakeProviderIDRepo()
	providerRepo.set("series-locked-art", &models.MediaItemProviderID{
		ContentID:  "series-locked-art",
		ItemType:   "series",
		Provider:   "custom",
		ProviderID: "series-123",
	})
	h.service.providerIDRepo = providerRepo

	_, err := h.service.mergeAndPersist(ctx, ProcessRequest{
		ContentID: "series-locked-art",
		Mode:      ModeManualRefresh,
		Language:  "en",
	}, &MetadataResult{
		HasMetadata: true,
		Title:       "Example Show",
		Year:        2024,
		ProviderIDs: map[string]string{"custom": "series-123"},
	}, []RemoteImage{
		{URL: posterSource, Type: ImagePoster},
		{URL: "https://images.example/other-poster.jpg", Type: ImagePoster, Rating: 9},
	}, nil, nil, "series")
	if err != nil {
		t.Fatalf("mergeAndPersist: %v", err)
	}

	got, err := h.itemRepo.GetByID(ctx, "series-locked-art")
	if err != nil {
		t.Fatalf("load item: %v", err)
	}
	if got.PosterPath != "" || got.PosterSourcePath != posterSource {
		t.Fatalf("poster = path %q source %q, want pending local source preserved", got.PosterPath, got.PosterSourcePath)
	}
	if got.LogoPath != "artwork/series-locked-art/logo.png" || got.LogoSourcePath != "tmdb://logo.png" {
		t.Fatalf("logo = path %q source %q, want cached logo unchanged", got.LogoPath, got.LogoSourcePath)
	}
}
