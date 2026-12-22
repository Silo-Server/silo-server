package jellycompat

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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

// A paused app repeats its position, and its stop often leaves out that it was
// paused. Neither may take the resume point back from the device that is
// playing, on any server.
func TestJellyfinPausedPlayKeepsANewerPoint(t *testing.T) {
	for _, tc := range []struct {
		name       string
		sameServer bool
	}{{"on the server that holds the play", true}, {"on another server", false}} {
		t.Run(tc.name, func(t *testing.T) {
			files, versions := twoPartMovie()
			handler, mgr, store := newVersionedReportHandler(t, true, versions, 42)
			handler.itemFiles = files
			want := func(step string, position float64) {
				t.Helper()
				if got, err := store.GetProgress(t.Context(), "profile-1", "movie-1"); err != nil || got == nil || got.PositionSeconds != position {
					t.Fatalf("%s: saved %+v, %v, want %v", step, got, err, position)
				}
			}
			postProgressReport(handler, partReport(handler, 42, 50, false))
			postProgressReport(handler, partReport(handler, 42, 50, true))
			want("paused", 50)
			bookmarkPartTwo(t, store)
			if !tc.sameServer {
				delete(mgr.sessions, "upstream-1")
			}
			postProgressReport(handler, partReport(handler, 42, 50, true))
			want("repeating the pause", 155)
			postStoppedReport(handler, partReport(handler, 42, 50, false))
			want("stopping", 155)
		})
	}
	t.Run("playing again", func(t *testing.T) {
		files, versions := twoPartMovie()
		handler, _, store := newVersionedReportHandler(t, true, versions, 42)
		handler.itemFiles = files
		bookmarkPartTwo(t, store)
		postProgressReport(handler, partReport(handler, 42, 55, false))
		postStoppedReport(handler, partReport(handler, 42, 58, false))
		if got, err := store.GetProgress(t.Context(), "profile-1", "movie-1"); err != nil || got == nil || got.PositionSeconds != 58 {
			t.Fatalf("saved %+v, %v, want 58", got, err)
		}
	})
}

func postStoppedReport(handler *PlaybackHandler, body string) {
	req := httptest.NewRequest(http.MethodPost, "/Sessions/Playing/Stopped", strings.NewReader(body))
	req = req.WithContext(context.WithValue(req.Context(), compatSessionKey, &Session{Token: "token-1", StreamAppUserID: 1, ProfileID: "profile-1"}))
	handler.HandleSessionPlayingStopped(httptest.NewRecorder(), req)
}

// The file a Jellyfin play names travels with its position, so a late stop of
// the single-file version can't rename the file a newer play saved.
func TestJellyfinStopKeepsANewerPlaysFile(t *testing.T) {
	files, versions := twoPartMovie()
	whole := testCompatVersion()
	whole.FileID, whole.Duration = 44, 240
	handler, _, store := newVersionedReportHandler(t, true, append(versions, whole), 44)
	handler.itemFiles = files
	postProgressReport(handler, partReport(handler, 44, 100, false))
	if got, err := store.GetProgress(t.Context(), "profile-1", "movie-1"); err != nil || got == nil || got.LastFileID == nil || *got.LastFileID != 44 {
		t.Fatalf("saved %+v, %v, want file 44", got, err)
	}
	bookmarkPartTwo(t, store)
	postStoppedReport(handler, partReport(handler, 44, 110, false))
	got, err := store.GetProgress(t.Context(), "profile-1", "movie-1")
	if err != nil || got == nil || got.PositionSeconds != 155 || got.LastFileID == nil || *got.LastFileID != 43 || got.FilePositionSeconds == nil || *got.FilePositionSeconds != 35 {
		t.Fatalf("saved %+v, %v, want 35 seconds into file 43", got, err)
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
			first: 43, position: 1, resuming: []int{43}, startingOver: []int{42, 43}},
		{name: "a Jellyfin play from before the upgrade", row: userstore.WatchProgress{PositionSeconds: 35, DurationSeconds: 120, LastFileID: new(43)},
			first: 43, position: 35, resuming: []int{43}, startingOver: []int{42, 43}},
		{name: "imported for the whole item", row: userstore.WatchProgress{PositionSeconds: 155, DurationSeconds: 240},
			first: 43, position: 35, resuming: []int{43}, startingOver: []int{42, 43}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, versions := twoPartMovie()
			data := seasonUserDataFromProgress(&tc.row)
			openResumedPart(&upstreamItemDetail{Versions: versions, UserData: data})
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

// A longer CD1 in another library doesn't hold back the end of this one.
func TestJellyfinEndOfAPartCountsItsOwnLibrary(t *testing.T) {
	_, versions := twoPartMovie()
	longer := versions[0]
	longer.FileID, longer.Duration, longer.LibraryID = 44, 130, 8
	detail := &upstreamItemDetail{Versions: append(versions, longer),
		UserData: &catalog.SeasonUserData{PositionSeconds: 120, DurationSeconds: 240, LastFileID: new(42), FilePositionSeconds: new(120.0)}}
	openResumedPart(detail)
	if got := detail.Versions[0].FileID; got != 43 {
		t.Fatalf("listed file %d first, want the second part", got)
	}
}

// A list row carries no versions. PlaybackInfo then opens the part the saved
// point is in, so the row's position has to count inside that part too.
func TestJellyfinListRowOpensTheNextPart(t *testing.T) {
	store := newJellycompatUserStore(t)
	provider := compatTestUserStoreProvider{store: store}
	files, _ := twoPartMovie()
	users := &directUserDataService{storeProvider: provider, files: files}
	items := &directContentService{storeProvider: provider, files: files}
	session := &Session{StreamAppUserID: 1, ProfileID: "profile-1"}
	for _, tc := range []struct {
		name            string
		file            int
		position, local float64
		want            float64
	}{
		{name: "inside the second part", file: 43, position: 155, local: 35, want: 35},
		{name: "the first part ended", file: 42, position: 120, local: 120, want: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := userstore.SavePlaybackReport(t.Context(), store, userstore.PlaybackReport{
				ProfileID: "profile-1", MediaItemID: "movie-1", Position: tc.position, Duration: 240,
				Hints: &userstore.VersionHints{FileID: tc.file, FilePositionSeconds: &tc.local}, Session: userstore.PlaybackSample{SessionID: "app"},
			}); err != nil {
				t.Fatal(err)
			}
			byItem, err := users.ListProgressByMediaItems(t.Context(), session, []string{"movie-1"})
			if err != nil {
				t.Fatal(err)
			}
			resumable, err := users.ListResumableProgress(t.Context(), session, []string{"movie-1"})
			if err != nil || len(resumable) != 1 {
				t.Fatalf("resumable = %+v, %v", resumable, err)
			}
			listed, err := users.ListProgress(t.Context(), session, "in_progress", 10, 0)
			if err != nil || len(listed) != 1 {
				t.Fatalf("listed = %+v, %v", listed, err)
			}
			page := []upstreamListItem{{ContentID: "movie-1", Type: "movie"}}
			items.enrichListItemsUserData(t.Context(), session, page)
			episode := upstreamEpisode{ContentID: "movie-1"}
			items.enrichEpisodeUserData(t.Context(), session, &episode)
			for name, dto := range map[string]*itemUserDataDTO{
				"by item":   userDataDTO("item", false, nil, false, byItem["movie-1"]),
				"resumable": userDataDTO("item", false, nil, false, &resumable[0]),
				"listed":    userDataDTO("item", false, nil, false, &listed[0]),
				"page":      userDataDTO("item", false, page[0].UserData, false, nil),
				"episode":   userDataDTO("item", false, episode.UserData, false, nil),
			} {
				if dto.PlaybackPositionTicks != secondsToTicks(tc.want) {
					t.Errorf("%s: %d ticks, want %v s", name, dto.PlaybackPositionTicks, tc.want)
				}
			}
		})
	}
}

// One file can replace both parts. The bookmark's place in a part then says
// nothing, but its place in the whole movie still does.
func TestJellyfinBookmarkOutlivesTheParts(t *testing.T) {
	whole := testCompatVersion()
	whole.FileID, whole.Duration = 44, 240
	row := userstore.WatchProgress{MediaItemID: "movie-1", PositionSeconds: 155, DurationSeconds: 240, LastFileID: new(43), FilePositionSeconds: new(35.0)}
	detail := &upstreamItemDetail{Versions: []catalog.FileVersion{whole}, UserData: seasonUserDataFromProgress(&row)}
	openResumedPart(detail)
	listed := row
	openListedPart(t.Context(), multipartFiles{{ID: 44, ContentID: "movie-1", Duration: 240}}, &listed)
	for name, data := range map[string]*catalog.SeasonUserData{"details": detail.UserData, "list": seasonUserDataFromProgress(&listed)} {
		if got := userDataDTO("item", false, data, false, nil).PlaybackPositionTicks; got != secondsToTicks(155) {
			t.Errorf("%s: %d ticks, want 155 s", name, got)
		}
	}
}

// The resume point can move between two ranges of one download, so a download
// that names no file keeps the catalog's first version.
func TestJellyfinDownloadIgnoresTheResumedPart(t *testing.T) {
	handler, encodedID, firstPart := newStaticDirectPlayHandler(t)
	files, versions := twoPartMovie()
	files[0].FilePath = handler.fileResolver.(testCompatFileResolver).file.FilePath
	files[1].FilePath = filepath.Join(t.TempDir(), "cd2.mkv")
	if err := os.WriteFile(files[1].FilePath, []byte("second part"), 0o600); err != nil {
		t.Fatal(err)
	}
	handler.downloads = newTestDownloadService(true, true, files...)
	detail := &upstreamItemDetail{ContentID: "movie-1", Type: "movie", Versions: versions,
		UserData: &catalog.SeasonUserData{PositionSeconds: 155, DurationSeconds: 240, LastFileID: new(43), FilePositionSeconds: new(35.0)}}
	openResumedPart(detail)
	if detail.Versions[0].FileID != 43 {
		t.Fatalf("listed file %d first, want the resumed part", detail.Versions[0].FileID)
	}
	handler.content = &stubContentService{detail: detail}
	if rec := serveDownload(handler, http.MethodGet, encodedID, nil); rec.Code != http.StatusOK || rec.Body.String() != firstPart {
		t.Fatalf("download answered %d %q, want the first part", rec.Code, rec.Body.String())
	}
}

// Editing the position from a Jellyfin app places it the way playing would.
func TestJellyfinPositionEditOnAMultipartItem(t *testing.T) {
	ticks := func(seconds int64) *int64 { return new(seconds * 10_000_000) }
	played := clientDate(time.Now().Add(-time.Hour))
	endOfFirstPart := func(ctx context.Context, store userstore.UserStore) error {
		_, err := userstore.SavePlaybackReport(ctx, store, userstore.PlaybackReport{ProfileID: "profile-1", MediaItemID: "movie-1", Position: 120, Duration: 240,
			Hints: &userstore.VersionHints{FileID: 42, FilePositionSeconds: new(120.0)}, Session: userstore.PlaybackSample{SessionID: "app"}})
		return err
	}
	// An import names no file and counts on the whole item.
	importedPosition := func(ctx context.Context, store userstore.UserStore) error {
		return errors.Join(store.ClearProgress(ctx, "profile-1", "movie-1"), store.SetProgressAt(ctx, "profile-1", "movie-1", 155, 240, false, time.Now()))
	}
	// An older server saved a finished last part with that part's length.
	finishedLastPart := func(ctx context.Context, store userstore.UserStore) error {
		return errors.Join(store.ClearProgress(ctx, "profile-1", "movie-1"), store.SetProgressAt(ctx, "profile-1", "movie-1", 0, 120, true, time.Now()),
			store.UpdateProgressHints(ctx, "profile-1", "movie-1", userstore.VersionHints{FileID: 43}))
	}
	for _, tc := range []struct {
		name   string
		req    updateUserDataRequest
		want   float64
		inFile float64
		file   int
		// missing takes the first part out of the catalog.
		missing bool
		// shorter adds a 60 second copy of the first part, listed before it.
		shorter bool
		// save leaves another bookmark than 35 seconds into the second part.
		save func(ctx context.Context, store userstore.UserStore) error
	}{
		{name: "position after the first part ended", save: endOfFirstPart, req: updateUserDataRequest{PlaybackPositionTicks: ticks(30)}, want: 150, inFile: 30, file: 43},
		{name: "position after finishing on an older server", save: finishedLastPart, req: updateUserDataRequest{PlaybackPositionTicks: ticks(30)}, want: 30, inFile: 30, file: 42},
		{name: "position over an import", save: importedPosition, req: updateUserDataRequest{PlaybackPositionTicks: ticks(35)}, want: 155, inFile: 35, file: 43},
		{name: "position while a part is missing", req: updateUserDataRequest{PlaybackPositionTicks: ticks(50)}, want: 155, inFile: 35, file: 43, missing: true},
		{name: "percentage while a part is missing", req: updateUserDataRequest{PlayedPercentage: new(25.0)}, want: 155, inFile: 35, file: 43, missing: true},
		{name: "position", req: updateUserDataRequest{PlaybackPositionTicks: ticks(50)}, want: 170, inFile: 50, file: 43},
		{name: "percentage", req: updateUserDataRequest{PlayedPercentage: new(25.0)}, want: 60, inFile: 60, file: 42},
		{name: "percentage at the end of a shorter copy", req: updateUserDataRequest{PlayedPercentage: new(25.0)}, want: 60, inFile: 60, file: 42, shorter: true},
		{name: "all of it", req: updateUserDataRequest{PlayedPercentage: new(100.0)}, want: 240, inFile: 120, file: 43},
		{name: "date only", req: updateUserDataRequest{LastPlayedDate: &played}, want: 155, inFile: 35, file: 43},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newJellycompatUserStore(t)
			provider := compatTestUserStoreProvider{store: store}
			files, _ := twoPartMovie()
			if tc.missing {
				files[0].MissingSince = new(time.Now())
			}
			if tc.shorter {
				shorter := *files[0]
				shorter.ID, shorter.Duration = 41, 60
				files = append(files, &shorter)
			}
			service := &directUserDataService{storeProvider: provider, watchState: watchstate.NewService(provider), files: files}
			bookmarkPartTwo(t, store)
			if tc.save != nil {
				if err := tc.save(t.Context(), store); err != nil {
					t.Fatal(err)
				}
			}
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
