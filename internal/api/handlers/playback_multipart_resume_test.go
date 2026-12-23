package handlers

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"

	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/playback/connectionstore"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// partServer plays one multipart movie for one profile through the real start,
// progress and stop calls.
type partServer struct {
	t       *testing.T
	handler *PlaybackHandler
	store   userstore.UserStore
	files   map[int]*models.MediaFile
	caller  PlaybackCaller
}

func moviePart(t *testing.T, id, index, duration int) *models.MediaFile {
	t.Helper()
	file := v3HandlerFixtureFile(t)
	file.ID, file.Duration, file.MediaFolderID = id, duration, 7
	file.PresentationKind, file.PresentationGroupKey = "multipart_movie", "movie"
	file.PresentationPartIndex, file.PresentationPartTotal = index, 2
	return file
}

func newPartServer(t *testing.T, files ...*models.MediaFile) *partServer {
	t.Helper()
	handler := audioLimitsHandlerV3(playback.SessionLimits{}, files[0], files...)
	stubCopySeekAnchorV3(handler)
	s := &partServer{t: t, handler: handler, store: newPlaybackTestStore(t), files: map[int]*models.MediaFile{},
		caller: PlaybackCaller{UserID: 1, ProfileID: "profile-1", InstallationID: serviceInstallation}}
	handler.StoreProvider = testUserStoreProvider{store: s.store}
	for _, file := range files {
		s.files[file.ID] = file
	}
	s.reloadCatalog()
	return s
}

// reloadCatalog makes the handler see the current files.
func (s *partServer) reloadCatalog() {
	var listed []*models.MediaFile
	for _, file := range s.files {
		listed = append(listed, file)
	}
	s.handler.fileResolver = mapPlaybackFileResolver{files: s.files}
	s.handler.FileVersionFetcher = testPlaybackFileVersionFetcher{byContent: map[string][]*models.MediaFile{"movie-1": listed}}
}

func (s *partServer) start(fileID int, configure ...func(*playback.StartRequestV3)) playback.DecisionResponseV3 {
	s.t.Helper()
	request := v3HandlerStartRequest()
	request.FileID, request.PlaybackAttemptID = fileID, "attempt-"+uuid.NewString()
	request.ClientFeatures = append(request.ClientFeatures, playback.FeatureMultipartItemTimelineV3)
	for _, apply := range configure {
		apply(&request)
	}
	started, err := s.handler.StartPlaybackV2(newAuthorizedPlaybackContext(), s.caller, request)
	if err != nil || started.PlaybackPlan == nil {
		s.t.Fatalf("start file %d: %v, %+v", fileID, err, started.Terminal)
	}
	s.handler.waitForPlaybackStartSideEffectsV3(s.t.Context(), started.SessionID)
	return started
}

func at(position float64) func(*playback.StartRequestV3) {
	return func(request *playback.StartRequestV3) { request.StartPosition = &position }
}

func pinned(request *playback.StartRequestV3) { request.AllowAlternateVersions = new(false) }

// olderClient leaves out the whole-item feature.
func olderClient(request *playback.StartRequestV3) {
	request.ClientFeatures = v3HandlerStartRequest().ClientFeatures
}

func (s *partServer) report(session string, sequence int64, position float64) {
	s.t.Helper()
	if _, err := s.handler.ApplyProgressV2(newAuthorizedPlaybackContext(), s.caller, session, PlaybackProgressCommand{Sequence: sequence, Position: position}); err != nil {
		s.t.Fatal(err)
	}
}

func (s *partServer) stop(session string, sequence int64, position float64) {
	s.t.Helper()
	if _, err := s.handler.StopPlaybackV2(newAuthorizedPlaybackContext(), s.caller, session, PlaybackStopCommand{StopID: uuid.NewString(), Sequence: sequence, Position: &position}); err != nil {
		s.t.Fatal(err)
	}
}

func (s *partServer) wantSaved(step string, position float64, completed bool) {
	s.t.Helper()
	got, err := s.store.GetProgress(s.t.Context(), "profile-1", "movie-1")
	if err != nil || got == nil || got.PositionSeconds != position || got.Completed != completed {
		s.t.Fatalf("%s: saved %+v, %v, want %v completed=%t", step, got, err, position, completed)
	}
}

func wantStart(t *testing.T, started playback.DecisionResponseV3, fileID int, position float64) {
	t.Helper()
	if plan := started.PlaybackPlan; plan.EffectiveMediaFileID != fileID || plan.Timeline.SourceStartSeconds != position {
		t.Fatalf("opened file %d at %v, want file %d at %v", plan.EffectiveMediaFileID, plan.Timeline.SourceStartSeconds, fileID, position)
	}
}

// bookmarkPartTwo leaves the profile 35 seconds into the second part.
func (s *partServer) bookmarkPartTwo(fileID int) {
	s.t.Helper()
	session := s.start(fileID, at(0)).SessionID
	s.report(session, 1, 30)
	s.stop(session, 2, 35)
}

func TestMultipartLateStopKeepsTheLaterPart(t *testing.T) {
	s := newPartServer(t, moviePart(t, 41, 1, 120), moviePart(t, 42, 2, 120))
	first := s.start(41, at(0)).SessionID
	s.report(first, 1, 110)
	second := s.start(42, at(0)).SessionID
	s.report(second, 1, 35)
	s.stop(first, 2, 119)
	s.wantSaved("after the first part's late stop", 155, false)
	s.stop(second, 2, 118)
	s.wantSaved("after the last part finished", 0, true)
}

// The saved file and the position inside it outlast a change to an earlier part.
func TestMultipartResumeSurvivesARescan(t *testing.T) {
	long := moviePart(t, 40, 1, 180)
	s := newPartServer(t, moviePart(t, 41, 1, 120), moviePart(t, 42, 2, 120), long)
	s.bookmarkPartTwo(42)
	s.wantSaved("bookmark", 215, false)
	long.MissingSince = new(time.Now())
	wantStart(t, s.start(41), 42, 35)
}

// A viewer who picked a version keeps it when resume opens another part.
func TestMultipartResumeKeepsThePickedVersion(t *testing.T) {
	low1, low2 := moviePart(t, 51, 1, 120), moviePart(t, 52, 2, 120)
	low1.Resolution, low2.Resolution = "720p", "720p"
	s := newPartServer(t, moviePart(t, 41, 1, 120), moviePart(t, 42, 2, 120), low1, low2)
	s.bookmarkPartTwo(42)
	wantStart(t, s.start(51, pinned), 52, 35)
	wantStart(t, s.start(51), 42, 35)
}

// A start that cannot open the saved point saves nothing until it passes it.
func TestMultipartStartThatCannotResumeKeepsTheBookmark(t *testing.T) {
	t.Run("pinned to a version without that part", func(t *testing.T) {
		uhd := moviePart(t, 41, 1, 120)
		uhd.Resolution = "1440p"
		s := newPartServer(t, uhd, moviePart(t, 42, 2, 120))
		s.bookmarkPartTwo(42)
		started := s.start(41, pinned)
		wantStart(t, started, 41, 0)
		s.report(started.SessionID, 1, 50)
		s.wantSaved("while the pinned first part plays", 155, false)
		// Another server holds no live copy of the session.
		if err := s.handler.sessionMgr.StopSession(started.SessionID); err != nil {
			t.Fatal(err)
		}
		s.report(started.SessionID, 2, 60)
		s.wantSaved("on another server", 155, false)
		s.stop(started.SessionID, 3, 70)
		s.wantSaved("after the stop", 155, false)
		if history, err := s.store.ListHistory(t.Context(), "profile-1", 10, 0); err != nil || len(history) != 2 {
			t.Fatalf("history = %+v, %v, want both plays", history, err)
		}
	})
	t.Run("a part is missing at start", func(t *testing.T) {
		two := moviePart(t, 42, 2, 120)
		s := newPartServer(t, moviePart(t, 41, 1, 120), two)
		s.bookmarkPartTwo(42)
		two.MissingSince = new(time.Now())
		started := s.start(41)
		wantStart(t, started, 41, 0)
		two.MissingSince = nil
		s.report(started.SessionID, 1, 50)
		s.wantSaved("after the part returned", 155, false)
		// Choosing to start over is the viewer's own change.
		over := s.start(41, at(0))
		s.report(over.SessionID, 1, 20)
		s.wantSaved("after starting over", 20, false)
	})
	t.Run("passing the point", func(t *testing.T) {
		one := moviePart(t, 41, 1, 120)
		s := newPartServer(t, one, moviePart(t, 42, 2, 120), moviePart(t, 43, 2, 120))
		s.bookmarkPartTwo(43)
		delete(s.files, 43)
		s.reloadCatalog()
		one.MissingSince = new(time.Now())
		started := s.start(42)
		wantStart(t, started, 42, 0)
		one.MissingSince = nil
		s.report(started.SessionID, 1, 10)
		s.wantSaved("short of the point", 155, false)
		s.report(started.SessionID, 2, 40)
		s.wantSaved("past the point", 160, false)
		s.report(started.SessionID, 3, 20)
		s.wantSaved("rewinding after it", 140, false)
	})
}

// A play that is still held must not bring back an item finished elsewhere.
func TestMultipartHoldOutlastsAnotherDeviceFinishing(t *testing.T) {
	two := moviePart(t, 42, 2, 120)
	s := newPartServer(t, moviePart(t, 41, 1, 120), two)
	s.bookmarkPartTwo(42)
	two.MissingSince = new(time.Now())
	tv := s.start(41).SessionID
	two.MissingSince = nil
	phone := s.start(42, at(0)).SessionID
	s.report(phone, 1, 118)
	s.wantSaved("finished on the phone", 0, true)
	s.report(tv, 1, 50)
	s.wantSaved("while the TV is still held", 0, true)
	s.stop(tv, 2, 60)
	s.wantSaved("after the TV stops", 0, true)
}

// Passing the point is remembered, even after another device saves.
func TestMultipartHoldStaysReleased(t *testing.T) {
	one := moviePart(t, 41, 1, 120)
	s := newPartServer(t, one, moviePart(t, 42, 2, 120), moviePart(t, 43, 2, 120))
	s.bookmarkPartTwo(43)
	delete(s.files, 43)
	s.reloadCatalog()
	one.MissingSince = new(time.Now())
	tv := s.start(42).SessionID
	one.MissingSince = nil
	s.report(tv, 1, 40)
	s.wantSaved("past the point", 160, false)
	phone := s.start(42, at(0)).SessionID
	s.report(phone, 1, 90)
	s.wantSaved("on the phone", 210, false)
	s.report(tv, 2, 20)
	s.wantSaved("rewinding on the TV, which plays now", 140, false)
}

// The saved whole-item position can be out of date. A rescan that makes the
// first part longer moves the point the play has to pass.
func TestMultipartHoldFollowsARescan(t *testing.T) {
	one := moviePart(t, 41, 1, 120)
	one.Resolution = "1440p"
	s := newPartServer(t, one, moviePart(t, 42, 2, 120))
	s.bookmarkPartTwo(42)
	one.Duration = 300
	started := s.start(41, pinned)
	wantStart(t, started, 41, 0)
	s.report(started.SessionID, 1, 200)
	s.wantSaved("200 seconds into the longer first part", 155, false)
}

// A heartbeat can release the hold while a stop is on its way. The stop's own
// read of the attempt is older, but its rewind still counts.
func TestMultipartStopSeesAReleasedHold(t *testing.T) {
	one := moviePart(t, 41, 1, 120)
	s := newPartServer(t, one, moviePart(t, 42, 2, 120), moviePart(t, 43, 2, 120))
	s.bookmarkPartTwo(43)
	delete(s.files, 43)
	s.reloadCatalog()
	one.MissingSince = new(time.Now())
	session := s.start(42).SessionID
	one.MissingSince = nil
	before, err := s.handler.PlanStoreV3.GetAttempt(t.Context(), session)
	if err != nil || holdUntilV3(before) != 155 {
		t.Fatalf("attempt = %+v, %v, want it held until 155", before, err)
	}
	s.report(session, 1, 40)
	attempts := s.handler.PlanStoreV3.(playback.ProgressStoreV3)
	receipt, _, err := attempts.StopAttempt(t.Context(), session, uuid.NewString(), &playback.ProgressSampleV3{Sequence: 2, Position: 20}, playback.StopMetadata{})
	if err != nil {
		t.Fatal(err)
	}
	s.handler.finalizeStopV2(newAuthorizedPlaybackContext(), attempts, before, session, receipt)
	s.wantSaved("rewinding and stopping", 140, false)
}

// A Jellyfin play from before the upgrade saved the position inside its file.
// Protecting that point has to compare the same clock.
func TestMultipartHoldPlacesAnOldJellyfinBookmark(t *testing.T) {
	one := moviePart(t, 41, 1, 120)
	one.Resolution = "1440p"
	s := newPartServer(t, one, moviePart(t, 42, 2, 120))
	if err := s.store.SetProgress(t.Context(), "profile-1", "movie-1", 35, 120, userstore.ProgressThresholds{}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.UpdateProgressHints(t.Context(), "profile-1", "movie-1", userstore.VersionHints{FileID: 42}); err != nil {
		t.Fatal(err)
	}
	started := s.start(41, pinned)
	wantStart(t, started, 41, 0)
	s.report(started.SessionID, 1, 90)
	s.wantSaved("35 seconds into part two", 35, false)
}

// A part can be deleted before the next scan notices.
func TestMultipartResumeWithADeletedCopy(t *testing.T) {
	for _, otherCopy := range []bool{true, false} {
		t.Run(fmt.Sprintf("otherCopy=%t", otherCopy), func(t *testing.T) {
			files := []*models.MediaFile{moviePart(t, 41, 1, 120), moviePart(t, 42, 2, 120)}
			if otherCopy {
				files = append(files, moviePart(t, 43, 2, 120))
			}
			s := newPartServer(t, files...)
			s.bookmarkPartTwo(42)
			if err := os.Remove(files[1].FilePath); err != nil {
				t.Fatal(err)
			}
			started := s.start(41)
			if otherCopy {
				wantStart(t, started, 43, 35)
				return
			}
			wantStart(t, started, 41, 0)
			s.report(started.SessionID, 1, 50)
			s.wantSaved("while part one plays", 155, false)
		})
	}
}

// A scan that finds one part left makes it a whole file again. The saved point
// was in a part, so it can't be read as a position in this file.
func TestMultipartBookmarkOutlivesTheOtherParts(t *testing.T) {
	for _, tc := range []struct {
		name      string
		left      *models.MediaFile
		configure []func(*playback.StartRequestV3)
		position  float64
		held      bool
		rewatch   bool
	}{
		{name: "only the first part is left", left: moviePart(t, 41, 1, 120), held: true},
		{name: "during a rewatch", left: moviePart(t, 41, 1, 120), held: true, rewatch: true},
		{name: "and an older client sends the saved position", left: moviePart(t, 41, 1, 120), configure: []func(*playback.StartRequestV3){olderClient, at(155)}, held: true},
		{name: "only the saved part is left", left: moviePart(t, 42, 2, 120), position: 35},
		{name: "only the saved part is left, longer than the point", left: moviePart(t, 42, 2, 200), configure: []func(*playback.StartRequestV3){at(155)}, position: 35},
		{name: "one file replaced both parts", left: moviePart(t, 44, 0, 240), position: 155},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newPartServer(t, moviePart(t, 41, 1, 120), moviePart(t, 42, 2, 120))
			if tc.rewatch {
				if err := s.store.MarkWatched(t.Context(), "profile-1", "movie-1", 240); err != nil {
					t.Fatal(err)
				}
			}
			s.bookmarkPartTwo(42)
			tc.left.PresentationPartTotal = 0
			s.files = map[int]*models.MediaFile{tc.left.ID: tc.left}
			s.reloadCatalog()
			started := s.start(tc.left.ID, tc.configure...)
			wantStart(t, started, tc.left.ID, tc.position)
			s.report(started.SessionID, 1, tc.position+10)
			if tc.held {
				s.wantSaved("while the other part plays", 155, tc.rewatch)
				s.stop(started.SessionID, 2, tc.position+20)
				s.wantSaved("after it stops", 155, tc.rewatch)
				return
			}
			s.wantSaved("playing on", tc.position+10, false)
		})
	}
}

// A client without the feature sends the saved whole-item position back as a
// position inside one file.
func TestOlderClientOpensAWholeItemBookmark(t *testing.T) {
	for _, tc := range []struct {
		name     string
		file     int
		options  []func(*playback.StartRequestV3)
		position float64
		wantFile int
		want     float64
	}{
		{name: "last played part", file: 42, position: 155, wantFile: 42, want: 35},
		{name: "with a rewind", file: 42, position: 148, wantFile: 42, want: 28},
		{name: "first part", file: 41, position: 155, wantFile: 42, want: 35},
		{name: "pinned to that part", file: 42, options: []func(*playback.StartRequestV3){pinned}, position: 155, wantFile: 42, want: 35},
		{name: "pinned to another part", file: 41, options: []func(*playback.StartRequestV3){pinned}, position: 155, wantFile: 41, want: 0},
		{name: "a position inside the file", file: 42, position: 20, wantFile: 42, want: 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newPartServer(t, moviePart(t, 41, 1, 120), moviePart(t, 42, 2, 120))
			s.bookmarkPartTwo(42)
			started := s.start(tc.file, append(tc.options, olderClient, at(tc.position))...)
			wantStart(t, started, tc.wantFile, tc.want)
			s.report(started.SessionID, 1, 60)
			s.stop(started.SessionID, 2, 70)
			s.wantSaved("after the older client played", 155, false)
		})
	}
}

// A 4K part the client can't play falls back to the same part in another
// library, and never to a different part.
func TestMultipartFallbackToAnotherLibrary(t *testing.T) {
	for _, samePart := range []bool{true, false} {
		t.Run(fmt.Sprintf("samePart=%t", samePart), func(t *testing.T) {
			f := newVersionChangeFixtureV3(t, func(f *versionChangeFixtureV3) {
				for i, file := range []*models.MediaFile{f.source, f.alternate} {
					file.PresentationKind, file.PresentationGroupKey, file.MediaFolderID = "multipart_movie", "movie", i+1
					file.PresentationPartIndex, file.PresentationPartTotal, file.Duration = 1, 2, 120
				}
				if !samePart {
					f.alternate.PresentationPartIndex = 2
				}
				f.startRequest.SubtitleTrackID, f.startRequest.SubtitleTrackIndex = "", nil
				f.startRequest.StartPosition = new(0.0)
				f.startRequest.BandwidthEstimateKbps = new(12000)
			})
			f.handler.waitForPlaybackStartSideEffectsV3(t.Context(), f.started.SessionID)
			want := f.source.ID
			if samePart {
				want = f.alternate.ID
			}
			if got := f.started.PlaybackPlan.EffectiveMediaFileID; got != want {
				t.Fatalf("played file %d, want %d", got, want)
			}
		})
	}
}

// A quality change can replace the playing copy with a shorter one. A sample
// retried from the longer copy is past the shorter one's end without having
// reached the end of the part.
func TestMultipartRetriedSampleFromALongerCopy(t *testing.T) {
	files := splitEpisodeParts()
	short := *files[42]
	short.ID, short.Duration = 43, 60
	files[43] = &short
	_, stop := newMultipartPersistHandler(t, files)
	if position, duration, completed := stop(65, 43); position != 185 || duration != 240 || completed {
		t.Fatalf("saved %v of %v completed=%t, want 185 of 240 in progress", position, duration, completed)
	}
}

// The playing copy's row can disappear before a replan. The requested copy of
// the same part continues at the same place.
func TestMultipartReplanFallsBackToTheRequestedCopy(t *testing.T) {
	f := newVersionChangeFixtureV3(t, func(f *versionChangeFixtureV3) {
		for _, file := range []*models.MediaFile{f.source, f.alternate} {
			file.PresentationKind, file.PresentationGroupKey = "multipart_movie", "movie"
			file.PresentationPartIndex, file.PresentationPartTotal, file.Duration = 2, 2, 120
		}
		f.startRequest.SubtitleTrackID, f.startRequest.SubtitleTrackIndex = "", nil
		f.startRequest.StartPosition = new(0.0)
		f.startRequest.BandwidthEstimateKbps = new(12000)
	})
	f.handler.waitForPlaybackStartSideEffectsV3(t.Context(), f.started.SessionID)
	plan := f.started.PlaybackPlan
	if plan.EffectiveMediaFileID != f.alternate.ID {
		t.Fatalf("played file %d, want the lower copy %d", plan.EffectiveMediaFileID, f.alternate.ID)
	}
	record, err := f.handler.PlanStoreV3.GetAttempt(t.Context(), f.started.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	f.handler.fileResolver = mapPlaybackFileResolver{files: map[int]*models.MediaFile{f.source.ID: f.source}}
	f.handler.FileVersionFetcher = testPlaybackFileVersionFetcher{byContent: map[string][]*models.MediaFile{f.source.ContentID: {f.source}}}
	nextContext := f.startRequest.ClientPlaybackContext
	nextContext.Output.OutputContextID = "route-2"
	next, _, _, failure := f.handler.executeReplanV3(httptest.NewRequest("POST", "/", nil).WithContext(newAuthorizedPlaybackContext()), record, playback.ReplanRequestV3{
		Operation: playback.ReplanOperationOutputChangeV3, PositionSeconds: 35,
		ProtocolVersion: playback.ProtocolV3, PlaybackAttemptID: f.startRequest.PlaybackAttemptID, ClientFeatures: f.startRequest.ClientFeatures,
		ReplanRequestID: "gone-output", FailedPlanID: plan.PlanID, PlanAttemptID: "gone-output-attempt",
		PlanAttemptKey: plan.PlanAttemptKey, AttemptCount: 1, SelectedTracks: plan.SelectedTracks,
		Capabilities: f.startRequest.Capabilities, ClientPlaybackContext: nextContext,
	})
	if failure != nil || next.PlaybackPlan == nil {
		t.Fatalf("replan failed: %s: %s", failure.reason, failure.message)
	}
	wantStart(t, next, f.source.ID, 35)
}

// A resume that opens another part keeps the label that says a remembered
// bandwidth limit lowered it, when the server also refines the audio there.
func TestMultipartResumeKeepsTheLimitLabelDB(t *testing.T) {
	pool := connectionTestPool(t)
	var user int
	if err := pool.QueryRow(t.Context(), `INSERT INTO users(username, role) VALUES ($1, 'user') RETURNING id`, fmt.Sprintf("multipart-limit-%d", time.Now().UnixNano())).Scan(&user); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.WithoutCancel(t.Context()), `DELETE FROM users WHERE id = $1`, user) })
	ac3 := models.AudioTrack{Language: "en", Codec: "ac3", Channels: 2, Layout: "stereo", Default: true}
	aac := models.AudioTrack{Language: "en", Codec: "aac", Channels: 2, Layout: "stereo"}
	first, high, low := moviePart(t, 90, 1, 120), moviePart(t, 91, 2, 120), moviePart(t, 92, 2, 120)
	first.CodecAudio, first.AudioTracks = "ac3", []models.AudioTrack{ac3}
	for _, file := range []*models.MediaFile{high, low} {
		file.CodecAudio, file.AudioTracks = "ac3", []models.AudioTrack{ac3, aac}
	}
	low.Bitrate = 4_000
	low.VideoTracks[0].Bitrate = 4_000

	handler := audioLimitsHandlerV3(playback.SessionLimits{TranscodingDisabled: true, AudioTranscodingDisabled: true}, first, first, high, low)
	stubCopySeekAnchorV3(handler)
	handler.JWTSecret = "multipart-limit-secret"
	handler.NodeKeys = nodeauthtest.SameKey("multipart-limit-secret")
	handler.Connections = &connectionstore.Store{Pool: pool}
	store := newPlaybackTestStore(t)
	handler.StoreProvider = testUserStoreProvider{store: store}
	if err := store.SetProgress(t.Context(), "profile-1", first.ContentID, 155, 240, userstore.ProgressThresholds{}); err != nil {
		t.Fatal(err)
	}
	ctx := apimw.SetProfileID(apimw.SetClaims(t.Context(), &auth.Claims{UserID: user, Role: "user", TokenType: auth.TokenTypeAccess}), "profile-1")
	ctx = clientip.SetContext(ctx, "203.0.113.7")
	start := func(attempt string) *playback.PlanV3 {
		t.Helper()
		request := v3HandlerStartRequest()
		request.FileID, request.PlaybackAttemptID, request.QualityPreference = first.ID, attempt, playback.QualityAutoV3
		request.ClientFeatures = append(request.ClientFeatures, playback.FeatureMultipartItemTimelineV3, playback.FeatureBufferingQualityV1)
		request.ClientPlaybackContext.Deliveries[playback.DeliveryClassProgressiveV3] = playback.DeliveryCapabilityV3{Enabled: true, SupportedOnDevice: true, Subtitles: playback.DeliverySubtitleCapabilitiesV3{SidecarText: true}}
		started, err := handler.StartPlaybackV2(ctx, PlaybackCaller{UserID: user, ProfileID: "profile-1", InstallationID: serviceInstallation, ConnectionDeviceID: "tv"}, request)
		if err != nil || started.PlaybackPlan == nil {
			t.Fatalf("start %s: %v, %+v", attempt, err, started.Terminal)
		}
		return started.PlaybackPlan
	}
	if plan := start("attempt-multipart-limit-1"); plan.EffectiveMediaFileID != high.ID || plan.BandwidthLimit != nil {
		t.Fatalf("without a limit played file %d with %+v, want %d unlimited", plan.EffectiveMediaFileID, plan.BandwidthLimit, high.ID)
	}
	key, _ := connectionstore.Key(ctx, handler.JWTSecret, connectionstore.ClassRegular, "")
	if err := handler.Connections.Observe(ctx, user, "tv", key, 6000); err != nil {
		t.Fatal(err)
	}
	if plan := start("attempt-multipart-limit-2"); plan.EffectiveMediaFileID != low.ID || plan.BandwidthLimit == nil {
		t.Fatalf("under the limit played file %d with %+v, want %d with the limit named", plan.EffectiveMediaFileID, plan.BandwidthLimit, low.ID)
	}
}
