package jellycompat

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/watchstate"
)

type multipartFiles []*models.MediaFile

func (f multipartFiles) GetByContentID(context.Context, string) ([]*models.MediaFile, error) {
	return f, nil
}

func (multipartFiles) GetByEpisodeID(context.Context, string) ([]*models.MediaFile, error) {
	return nil, nil
}

// twoPartMovie is CD1 (file 42) and CD2 (file 43), 120 seconds each.
func twoPartMovie() (multipartFiles, []catalog.FileVersion) {
	var files multipartFiles
	var versions []catalog.FileVersion
	for i, id := range []int{42, 43} {
		files = append(files, &models.MediaFile{ID: id, ContentID: "movie-1", MediaFolderID: 7, Duration: 120, PresentationKind: "multipart_movie",
			PresentationGroupKey: "movie", PresentationPartIndex: i + 1, PresentationPartTotal: 2})
		version := testCompatVersion()
		version.FileID, version.Duration, version.PresentationKind, version.PresentationGroupKey = id, 120, "multipart_movie", "movie"
		version.PresentationPartIndex, version.PresentationPartTotal = i+1, 2
		versions = append(versions, version)
	}
	return files, versions
}

func partReport(handler *PlaybackHandler, fileID int, position float64, paused bool) string {
	return fmt.Sprintf(`{"PlaySessionId":"play-1","MediaSourceId":%q,"PositionTicks":%d,"IsPaused":%t}`,
		handler.codec.EncodeIntID(EncodedIDMediaSource, int64(fileID)), int64(position*10_000_000), paused)
}

// A Jellyfin app reports a position inside one version. The item saves it on
// its whole timeline, where only the last part can finish it.
func TestJellyfinReportSavesAPartOnTheWholeItem(t *testing.T) {
	for _, tc := range []struct {
		name      string
		file      int
		position  float64
		want      float64
		completed bool
	}{
		{name: "second part", file: 43, position: 35, want: 155},
		{name: "end of the first part", file: 42, position: 119, want: 119},
		{name: "end of the last part", file: 43, position: 118, want: 0, completed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files, versions := twoPartMovie()
			handler, _, store := newVersionedReportHandler(t, true, versions, tc.file)
			handler.itemFiles = files
			postProgressReport(handler, partReport(handler, tc.file, tc.position, false))
			got, err := store.GetProgress(t.Context(), "profile-1", "movie-1")
			if err != nil || got == nil || got.PositionSeconds != tc.want || got.DurationSeconds != 240 || got.Completed != tc.completed {
				t.Fatalf("saved %+v, %v, want %v of 240 completed=%t", got, err, tc.want, tc.completed)
			}
		})
	}
}

// A paused app repeats its position. That must not take the resume point back
// from the device that is playing.
func TestJellyfinPausedReportKeepsANewerPoint(t *testing.T) {
	files, versions := twoPartMovie()
	handler, _, store := newVersionedReportHandler(t, true, versions, 42)
	handler.itemFiles = files
	postProgressReport(handler, partReport(handler, 42, 50, false))
	postProgressReport(handler, partReport(handler, 42, 50, true))
	if err := store.SetProgress(t.Context(), "profile-1", "movie-1", 155, 240, userstore.ProgressThresholds{}); err != nil {
		t.Fatal(err)
	}
	postProgressReport(handler, partReport(handler, 42, 50, true))
	if got, err := store.GetProgress(t.Context(), "profile-1", "movie-1"); err != nil || got == nil || got.PositionSeconds != 155 {
		t.Fatalf("saved %+v, %v, want the other device's 155", got, err)
	}
	postProgressReport(handler, partReport(handler, 42, 55, false))
	if got, err := store.GetProgress(t.Context(), "profile-1", "movie-1"); err != nil || got == nil || got.PositionSeconds != 55 {
		t.Fatalf("saved %+v, %v, want 55 once it plays again", got, err)
	}
}

// Jellyfin resumes from a position inside the first version it lists.
func TestJellyfinOpensTheResumedPart(t *testing.T) {
	for _, tc := range []struct {
		name         string
		row          userstore.WatchProgress
		first        int
		position     float64
		resuming     []int
		startingOver []int
	}{
		{name: "second part", row: userstore.WatchProgress{PositionSeconds: 155, DurationSeconds: 240, LastFileID: new(43), FilePositionSeconds: new(35.0)},
			first: 43, position: 35, resuming: []int{43}, startingOver: []int{42, 43}},
		{name: "the first part ended", row: userstore.WatchProgress{PositionSeconds: 120, DurationSeconds: 240, LastFileID: new(42), FilePositionSeconds: new(120.0)},
			first: 43, position: 0, resuming: []int{43}, startingOver: []int{42, 43}},
		{name: "saved inside one file", row: userstore.WatchProgress{PositionSeconds: 35, DurationSeconds: 120, LastFileID: new(43)},
			first: 42, position: 35, resuming: []int{42, 43}, startingOver: []int{42, 43}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, versions := twoPartMovie()
			data := seasonUserDataFromProgress(&tc.row)
			openResumedPart(versions, data)
			entry := toUpstreamProgress(tc.row)
			dto := userDataDTO("item", false, data, false, &entry)
			if versions[0].FileID != tc.first || dto.PlaybackPositionTicks != secondsToTicks(tc.position) {
				t.Errorf("first version %d at %d ticks, want %d at %v s", versions[0].FileID, dto.PlaybackPositionTicks, tc.first, tc.position)
			}
			if want := tc.row.PositionSeconds / tc.row.DurationSeconds * 100; dto.PlayedPercentage != want {
				t.Errorf("played %v%%, want %v%% of the whole item", dto.PlayedPercentage, want)
			}
			for _, offer := range []struct {
				resuming bool
				want     []int
			}{{true, tc.resuming}, {false, tc.startingOver}} {
				var got []int
				for _, version := range playbackVersions(versions, data, offer.resuming) {
					got = append(got, version.FileID)
				}
				if fmt.Sprint(got) != fmt.Sprint(offer.want) {
					t.Errorf("resuming=%t offers %v, want %v", offer.resuming, got, offer.want)
				}
			}
		})
	}
}

// Editing the position from a Jellyfin app places it the way playing would.
func TestJellyfinPositionEditOnAMultipartItem(t *testing.T) {
	files, _ := twoPartMovie()
	ticks := func(seconds int64) *int64 { return new(seconds * 10_000_000) }
	played := clientDate(time.Now().Add(-time.Hour))
	for _, tc := range []struct {
		name   string
		req    updateUserDataRequest
		want   float64
		inFile float64
		file   int
	}{
		{name: "position", req: updateUserDataRequest{PlaybackPositionTicks: ticks(50)}, want: 170, inFile: 50, file: 43},
		{name: "percentage", req: updateUserDataRequest{PlayedPercentage: new(25.0)}, want: 60, inFile: 60, file: 42},
		{name: "date only", req: updateUserDataRequest{LastPlayedDate: &played}, want: 155, inFile: 35, file: 43},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newJellycompatUserStore(t)
			provider := compatTestUserStoreProvider{store: store}
			service := &directUserDataService{storeProvider: provider, watchState: watchstate.NewService(provider), files: files}
			bookmarkPartTwo(t, store)
			if err := service.UpdateUserData(t.Context(), &Session{StreamAppUserID: 1, ProfileID: "profile-1"}, "movie-1", 240, tc.req); err != nil {
				t.Fatal(err)
			}
			got, err := store.GetProgress(t.Context(), "profile-1", "movie-1")
			if err != nil || got == nil || got.PositionSeconds != tc.want || got.DurationSeconds != 240 ||
				got.LastFileID == nil || *got.LastFileID != tc.file || got.FilePositionSeconds == nil || *got.FilePositionSeconds != tc.inFile {
				t.Fatalf("saved %+v, %v, want %v of 240 with %v inside file %d", got, err, tc.want, tc.inFile, tc.file)
			}
		})
	}
}

// bookmarkPartTwo leaves the profile 35 seconds into CD2.
func bookmarkPartTwo(t *testing.T, store userstore.UserStore) {
	t.Helper()
	if _, err := userstore.SavePlaybackReport(t.Context(), store, userstore.PlaybackReport{
		ProfileID: "profile-1", MediaItemID: "movie-1", Position: 155, Duration: 240,
		Hints: &userstore.VersionHints{FileID: 43, FilePositionSeconds: new(35.0)}, Session: userstore.PlaybackSample{SessionID: "earlier"},
	}); err != nil {
		t.Fatal(err)
	}
}
