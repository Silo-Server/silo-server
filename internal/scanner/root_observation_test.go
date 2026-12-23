package scanner

import (
	"context"

	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

func TestObserveRootPicksTheTitleFolder(t *testing.T) {
	for _, tc := range []struct{ libraryType, path, want string }{
		{"mixed", "/movies/The Bay (2019) {tvdbid-368807}/The Bay (2019)/The Bay (2019) S01E01.mkv", "/movies/The Bay (2019) {tvdbid-368807}"},
		{"movies", "/movies/Bagman {tmdb-814889}/Bagman.2024.2160p.WEB-DL.mkv", "/movies/Bagman {tmdb-814889}"},
		{"movies", "/movies/Puppet Master (1989)/Transformers.Armada.2002.1080p.BluRay.mkv", "/movies/Puppet Master (1989)"},
	} {
		if got, _ := ObserveRoot(tc.path, tc.libraryType); got.RootPath != tc.want {
			t.Errorf("root of %s = %q, want %q", tc.path, got.RootPath, tc.want)
		}
	}
}

type fakeObservedRootLister struct {
	files []*models.MediaFile
	err   error
	calls int
}

func (l *fakeObservedRootLister) ListByObservedRootPath(context.Context, int, string) ([]*models.MediaFile, error) {
	l.calls++
	return l.files, l.err
}

func TestObserveFileRoot_SeriesIgnoresSiblingTags(t *testing.T) {
	const root = "/tv/Severance (2022)"
	lister := &fakeObservedRootLister{files: []*models.MediaFile{
		{FilePath: root + "/Season 01/Severance (2022) - S01E01 {tvdb-371980}.mkv"},
	}}
	observation, ok, err := observeFileRoot(context.Background(), lister, 1, root+"/Season 01/Severance (2022) - S01E02.mkv", "tv")
	if err != nil || !ok {
		t.Fatalf("observeFileRoot() = (%+v, %v, %v)", observation, ok, err)
	}
	if observation.Reason != RootObservationReasonMissingFolderIDs {
		t.Fatalf("Reason = %q, want %q", observation.Reason, RootObservationReasonMissingFolderIDs)
	}
	if lister.calls != 0 {
		t.Fatalf("series observation listed siblings %d times, want 0", lister.calls)
	}
}

func TestObserveRoot_TaggedEpisodeLeavesSeriesFlagged(t *testing.T) {
	observation, ok := ObserveRoot("/tv/Severance (2022)/Season 01/Severance (2022) - S01E01 {tvdb-371980}.mkv", "tv")
	if !ok {
		t.Fatal("expected observation")
	}
	if observation.HasProviderIDs || observation.Reason != RootObservationReasonMissingFolderIDs {
		t.Fatalf("observation = %+v, want the series root flagged", observation)
	}
}
