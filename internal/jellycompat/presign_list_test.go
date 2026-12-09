package jellycompat

import (
	"context"
	"errors"
	"slices"
	"testing"
)

type fakeEpisodeStills struct {
	stills map[string]string
	err    error
	asked  []string
}

func (f *fakeEpisodeStills) EpisodeStillPaths(_ context.Context, ids []string) (map[string]string, error) {
	f.asked = append(f.asked, ids...)
	return f.stills, f.err
}

// attachEpisodeStills reads stills only for episode rows that lack one, and a
// failed read leaves the rows as they were.
func TestAttachEpisodeStills(t *testing.T) {
	rows := func() []upstreamListItem {
		return []upstreamListItem{
			{ContentID: "movie-1", Type: compatMovieType, PosterPath: "local/movie-1/poster/original.r1.webp"},
			{ContentID: "episode-1", Type: "episode", PosterPath: "local/season-1/poster/original.r1.webp"},
			{ContentID: "episode-2", Type: "episode", StillPath: "local/episode-2/still/original.r1.webp"},
			{ContentID: "episode-3", Type: "episode"},
		}
	}

	source := &fakeEpisodeStills{stills: map[string]string{"episode-1": "local/episode-1/still/original.r1.webp"}}
	items := rows()
	attachEpisodeStills(context.Background(), source, items)
	if want := []string{"episode-1", "episode-3"}; !slices.Equal(source.asked, want) {
		t.Fatalf("asked for %v, want %v", source.asked, want)
	}
	if got := items[1].StillPath; got != "local/episode-1/still/original.r1.webp" {
		t.Fatalf("episode-1 still = %q", got)
	}
	if got := items[2].StillPath; got != "local/episode-2/still/original.r1.webp" {
		t.Fatalf("episode-2 kept still = %q", got)
	}
	if items[0].StillPath != "" || items[3].StillPath != "" {
		t.Fatalf("movie or still-less episode gained a still: %+v", items)
	}

	failing := &fakeEpisodeStills{err: errors.New("database down")}
	items = rows()
	attachEpisodeStills(context.Background(), failing, items)
	if items[1].StillPath != "" {
		t.Fatalf("a failed read set a still: %q", items[1].StillPath)
	}
}
