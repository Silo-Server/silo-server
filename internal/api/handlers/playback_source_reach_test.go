package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// With a title's 4K version on an offline drive, a start that leaves the
// version to the server plays the one on a healthy drive. A pinned start, and
// one whose other version the viewer may not play or is offline too, fails.
// Nothing is marked missing either way.
func TestStartPlaybackV2PlaysAnotherVersionWhenRequestedOneIsOutOfReach(t *testing.T) {
	offline := filepath.Join(t.TempDir(), "unmounted")
	for _, tc := range []struct {
		name      string
		change    func(start *playback.StartRequestV3, alternate *models.MediaFile)
		wantPlays bool
	}{
		{"version left to the server", func(*playback.StartRequestV3, *models.MediaFile) {}, true},
		{"version pinned", func(start *playback.StartRequestV3, _ *models.MediaFile) {
			start.AllowAlternateVersions = new(false)
		}, false},
		{"other version in a restricted library", func(_ *playback.StartRequestV3, alternate *models.MediaFile) {
			alternate.MediaFolderID = 2
		}, false},
		{"other version on the same drive", func(_ *playback.StartRequestV3, alternate *models.MediaFile) {
			alternate.FilePath = filepath.Join(offline, "Movie", "movie-1080p.mp4")
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := uhdSourceFileV3(t)
			source.MediaFolderID = 1
			alternate := lowerAlternateFileV3(source)
			source.FilePath = filepath.Join(offline, "Movie", "movie-4k.mp4")
			startRequest := v3HandlerStartRequest()
			tc.change(&startRequest, alternate)

			sessionMgr := playback.NewSessionManager(0, 0)
			marker := &recordingMissingMarker{roots: []string{offline}}
			handler := newKeyedPlaybackHandler(sessionMgr, mapPlaybackFileResolver{files: map[int]*models.MediaFile{source.ID: source, alternate.ID: alternate}})
			handler.FileVersionFetcher = testPlaybackFileVersionFetcher{byContent: map[string][]*models.MediaFile{source.ContentID: {source, alternate}}}
			handler.SettingsRepo = &mutablePlaybackSettingsV3{values: map[string]string{}}
			handler.ItemAccess = allowAllPlaybackItemAccess{}
			handler.MissingMarker = marker

			ctx := access.SetScope(newAuthorizedPlaybackContext(), access.Scope{UserID: 1, ProfileID: "profile-1", AllowedLibraryIDs: []int{1}, LibrariesRestricted: true})
			rr := httptest.NewRecorder()
			serveStartPlaybackV2(t, handler, rr, httptest.NewRequest(http.MethodPost, "/api/v2/playback/start",
				strings.NewReader(marshalV3StartRequest(t, startRequest))).WithContext(ctx))

			if len(marker.ids) != 0 {
				t.Fatalf("marked ids = %v, want none", marker.ids)
			}
			if !tc.wantPlays {
				if rr.Code != http.StatusNotFound || len(sessionMgr.AllSessions()) != 0 {
					t.Fatalf("status = %d with %d sessions, want 404 with none; body = %s", rr.Code, len(sessionMgr.AllSessions()), rr.Body.String())
				}
				return
			}
			if rr.Code != http.StatusCreated {
				t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
			}
			var response playback.DecisionResponseV3
			if err := json.Unmarshal(rr.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			plan := response.PlaybackPlan
			if plan == nil || plan.EffectiveMediaFileID != alternate.ID || plan.RequestedMediaFileID != source.ID {
				t.Fatalf("terminal = %#v, plan = %#v, want version %d in place of %d", response.Terminal, plan, alternate.ID, source.ID)
			}
		})
	}
}

// Under a healthy library root, a symlink into a lost mount says nothing about
// the file, as for the scanner. A file deleted from a linked folder that is
// still there is marked missing.
func TestPreflightPlaybackFileKeepsFilesBehindDanglingLinks(t *testing.T) {
	root, share := t.TempDir(), t.TempDir()
	for link, target := range map[string]string{
		"file.mkv": filepath.Join(share, "unmounted", "file.mkv"),
		"Offline":  filepath.Join(share, "unmounted"),
		"Online":   share,
	} {
		if err := os.Symlink(target, filepath.Join(root, link)); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name, path string
		wantMarked []int
	}{
		{"the file is a dangling link", "file.mkv", nil},
		{"a folder above the file is a dangling link", "Offline/Show/Season 01/episode.mkv", nil},
		{"the linked folder is there without the file", "Online/Show/episode.mkv", []int{42}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			marker := &recordingMissingMarker{roots: []string{root}}
			err := preflightPlaybackFile(t.Context(), &models.MediaFile{ID: 42, FilePath: filepath.Join(root, tc.path)}, marker, nil)
			if !isPlaybackFileMissing(err) {
				t.Fatalf("preflight error = %v, want the file reported missing", err)
			}
			if !slices.Equal(marker.ids, tc.wantMarked) {
				t.Fatalf("marked ids = %v, want %v", marker.ids, tc.wantMarked)
			}
		})
	}
}

// stalledRootsMarker is a library whose missing-file check never finishes.
type stalledRootsMarker struct{ recordingMissingMarker }

func (*stalledRootsMarker) LibraryRoots(ctx context.Context, _ int) ([]string, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// The versions of a title that share a stalled drive cost a start one wait
// between them, not one each.
func TestMissingFileChecksOfOneStartShareADeadline(t *testing.T) {
	root := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		ctx := withSourceReachV3(t.Context())
		marker := &stalledRootsMarker{}
		began := time.Now()
		for id := 1; id <= 3; id++ {
			file := &models.MediaFile{ID: id, FilePath: filepath.Join(root, "missing.mkv")}
			if err := preflightPlaybackFile(ctx, file, marker, nil); !isPlaybackFileUnconfirmed(err) {
				t.Fatalf("file %d: preflight error = %v, want it out of reach", id, err)
			}
		}
		if waited := time.Since(began); waited != missingFileCheckTimeout {
			t.Fatalf("waited %v, want %v for all versions together", waited, missingFileCheckTimeout)
		}
	})
}

// While another version plays in place of one that is out of reach, a font
// request for the requested version fails without ending the playback.
func TestSubtitleFontsOfVersionOutOfReachKeepPlayback(t *testing.T) {
	manager := playback.NewSessionManager(0, 0)
	session, err := manager.StartSessionWithFiles(1, "profile-1", 101, 100, playback.PlayDirect, false)
	if err != nil {
		t.Fatal(err)
	}
	requested := &models.MediaFile{ID: 100, FilePath: filepath.Join(t.TempDir(), "unmounted", "movie.mkv")}
	handler := NewStreamHandler(manager, testPlaybackFileResolver{file: requested})
	_, err = handler.SubtitleFonts(newAuthorizedPlaybackContext(), SubtitleFontRequest{SessionID: session.ID, Track: "0", Query: url.Values{"file_id": {"100"}}})
	if failure, ok := errors.AsType[*APIError](err); !ok || failure.Status != http.StatusNotFound {
		t.Fatalf("fonts of the version out of reach = %v, want 404", err)
	}
	if _, err := manager.GetSession(session.ID); err != nil {
		t.Fatalf("the playing session ended: %v", err)
	}
}
