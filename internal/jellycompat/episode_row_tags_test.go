package jellycompat

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/config"
)

// A catalog episode row (search, search hints, recursive browse) carries the
// season or series poster as its poster. The episode's Primary route never
// shows that poster: it shows the episode's still, else the series backdrop. The
// row's Primary tag must name that image, or the route never finds the tag and
// every request for it is revalidated and reads the item's stored languages.
func TestEpisodeRowPrimaryTagNamesTheImageTheRouteShows(t *testing.T) {
	m := episodeTagMapper()

	const (
		seasonPoster   = "local/season-1/poster/original.r1.webp"
		seriesBackdrop = "local/series-1/backdrop/original.r1.webp"
		still          = "local/episode-1/still/original.r1.webp"
	)
	row := upstreamListItem{
		ContentID:    "episode-1",
		Type:         "episode",
		PosterURL:    "https://images.example/season.webp",
		PosterPath:   seasonPoster,
		BackdropURL:  "https://images.example/backdrop.webp",
		BackdropPath: seriesBackdrop,
	}

	cases := []struct {
		name  string
		still string
		want  string
	}{
		{name: "episode with a still", still: still, want: still},
		{name: "episode without a still", still: "", want: seriesBackdrop},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			item := row
			item.StillPath = tc.still
			dto := m.itemFromList(item, false, nil, nil)
			want := itemImageTag(m.imageTagSigner, item.ContentID, compatImagePrimary, tc.want)
			if got := dto.ImageTags[compatImagePrimary]; got != want {
				t.Fatalf("Primary tag = %q, want the tag of %s (%q); the season poster's tag is %q",
					got, tc.want, want, itemImageTag(m.imageTagSigner, item.ContentID, compatImagePrimary, seasonPoster))
			}
		})
	}
}

// An episode advertises its series' thumb only when the Thumb route can show
// the image the tag names: the series' own thumb, or a backdrop that resolved.
func TestEpisodeParentThumbNeedsAnImageTheRouteShows(t *testing.T) {
	m := episodeTagMapper()
	const (
		thumb    = "local/series-1/thumb/original.r1.webp"
		backdrop = "local/series-1/backdrop/original.r1.webp"
	)
	cases := []struct {
		name   string
		series seriesImageSet
		want   string
	}{
		{name: "own thumb", series: seriesImageSet{ContentID: "series-1", ThumbPath: thumb}, want: thumb},
		{name: "resolved backdrop", series: seriesImageSet{ContentID: "series-1", BackdropPath: backdrop, BackdropURL: "https://images.example/backdrop.webp"}, want: backdrop},
		{name: "unresolved backdrop", series: seriesImageSet{ContentID: "series-1", BackdropPath: backdrop}, want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dto := baseItemDTO{SeriesID: "encoded-series-1"}
			m.applySeriesImages(&dto, tc.series)
			want := ""
			if tc.want != "" {
				want = itemImageTag(m.imageTagSigner, "series-1", compatImageThumb, tc.want)
			}
			if dto.ParentThumbImageTag != want {
				t.Fatalf("ParentThumbImageTag = %q, want %q", dto.ParentThumbImageTag, want)
			}
			if (dto.ParentThumbItemID != "") != (want != "") {
				t.Fatalf("ParentThumbItemId = %q with tag %q", dto.ParentThumbItemID, dto.ParentThumbImageTag)
			}
		})
	}
}

// An episode detail carries its still as its poster. Its Primary tag names the
// still, the tag the episode's list rows carry and its route accepts, not the
// series backdrop.
func TestEpisodeDetailPrimaryTagNamesItsStill(t *testing.T) {
	m := episodeTagMapper()
	const (
		still          = "local/episode-1/still/original.r1.webp"
		seriesBackdrop = "local/series-1/backdrop/original.r1.webp"
	)
	dto := m.itemFromDetail(upstreamItemDetail{
		ContentID:    "episode-1",
		Type:         compatEpisodeType,
		PosterURL:    "https://images.example/still.webp",
		PosterPath:   still,
		BackdropURL:  "https://images.example/backdrop.webp",
		BackdropPath: seriesBackdrop,
	}, false, nil)
	if got, want := dto.ImageTags[compatImagePrimary], itemImageTag(m.imageTagSigner, "episode-1", compatImagePrimary, still); got != want {
		t.Fatalf("Primary tag = %q, want the still's tag %q; the backdrop's tag is %q",
			got, want, itemImageTag(m.imageTagSigner, "episode-1", compatImagePrimary, seriesBackdrop))
	}
}

// episodeTagMapper is a mapper that signs tags with a fixed test secret.
func episodeTagMapper() *mapper {
	return newMapper(NewResourceIDCodec(), &config.Config{Auth: config.AuthConfig{JWTSecret: "episode-row-tag-secret"}})
}
