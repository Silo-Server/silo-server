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

// episodeTagMapper is a mapper that signs tags with a fixed test secret.
func episodeTagMapper() *mapper {
	return newMapper(NewResourceIDCodec(), &config.Config{Auth: config.AuthConfig{JWTSecret: "episode-row-tag-secret"}})
}
