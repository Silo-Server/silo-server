package scanner

import (
	"os"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

func TestSplitAudiobookReconcileRootsProtectsOnlyFailedPaths(t *testing.T) {
	scans := []audiobookRootScan{
		{
			root: "/library/clean",
			seenPaths: map[string]bool{
				"/library/clean/book/track.mp3": true,
			},
		},
		{
			root: "/library/partial",
			candidates: []string{
				"/library/partial/found-book",
			},
			seenPaths: map[string]bool{
				"/library/partial/found-book/track.mp3": true,
			},
			walkFailures: []string{"/library/partial/unreadable"},
		},
		{
			root:    "/library/missing",
			rootErr: os.ErrNotExist,
		},
		{
			root:         "/library/unreadable",
			walkFailures: []string{"/library/unreadable"},
		},
	}

	roots, seen, protected := splitAudiobookReconcileRoots(scans)
	if !reflect.DeepEqual(roots, []string{"/library/clean", "/library/partial"}) {
		t.Fatalf("roots = %#v, want clean and partial roots", roots)
	}
	if !seen["/library/clean/book/track.mp3"] {
		t.Fatalf("seen missing clean-root track: %#v", seen)
	}
	if !seen["/library/partial/found-book/track.mp3"] {
		t.Fatalf("seen missing readable partial-root track: %#v", seen)
	}
	wantProtected := []string{"/library/partial/unreadable", "/library/missing", "/library/unreadable"}
	if !reflect.DeepEqual(protected, wantProtected) {
		t.Fatalf("protected = %#v, want %#v", protected, wantProtected)
	}
}

// An admin's locked fields survive a changed-book rescan, and the fields left
// unlocked follow the new tags: a retagged date moves the year and the release
// date together. The item's overview starts empty, as after an
// admin clears a bad tag description.
func TestApplyBookToMediaItemKeepsLockedFields(t *testing.T) {
	book := &parsedAudiobook{
		Title:       "Tagged Title",
		Year:        2001,
		ReleaseDate: "2001-02-03",
		Genres:      []string{"Tagged Genre"},
		Publisher:   "Tagged Press",
		Overview:    "Tagged overview",
	}
	edited := "2020-05-06"
	tagged := "2001-02-03"
	newItem := func(locked ...int) *models.MediaItem {
		return &models.MediaItem{
			Title:        "Admin Title",
			Year:         2020,
			ReleaseDate:  &edited,
			Genres:       []string{"Admin Genre"},
			Studios:      []string{"Admin Studio"},
			LockedFields: locked,
		}
	}

	for _, tc := range []struct {
		name         string
		locked       []int
		wantTitle    string
		wantYear     int
		wantRelease  string
		wantGenres   []string
		wantStudios  []string
		wantOverview string
	}{
		{"nothing locked", nil, "Tagged Title", 2001, tagged, []string{"Admin Genre", "Tagged Genre"}, []string{"Admin Studio", "Tagged Press"}, "Tagged overview"},
		{
			"everything locked", []int{lockedFieldName, lockedFieldReleaseDates, lockedFieldGenres, lockedFieldStudios, lockedFieldOverview},
			"Admin Title", 2020, edited, []string{"Admin Genre"}, []string{"Admin Studio"}, "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			item := newItem(tc.locked...)
			applyBookToMediaItem(item, book, false)
			if item.Title != tc.wantTitle {
				t.Errorf("Title = %q, want %q", item.Title, tc.wantTitle)
			}
			if item.Year != tc.wantYear {
				t.Errorf("Year = %d, want %d", item.Year, tc.wantYear)
			}
			if item.ReleaseDate == nil || *item.ReleaseDate != tc.wantRelease {
				t.Errorf("ReleaseDate = %v, want %q", item.ReleaseDate, tc.wantRelease)
			}
			if !slices.Equal(item.Genres, tc.wantGenres) {
				t.Errorf("Genres = %v, want %v", item.Genres, tc.wantGenres)
			}
			if !slices.Equal(item.Studios, tc.wantStudios) {
				t.Errorf("Studios = %v, want %v", item.Studios, tc.wantStudios)
			}
			if item.Overview != tc.wantOverview {
				t.Errorf("Overview = %q, want %q", item.Overview, tc.wantOverview)
			}
		})
	}
}

func skipFileFromMediaFile(mf *models.MediaFile) audiobookSkipFile {
	facts := mf.AudioOnlyProbeFacts()
	audioVer := -1
	if mf.AudioDetails != nil {
		audioVer = mf.AudioDetails.Version
	}
	return audiobookSkipFile{
		observedRootPath:       mf.ObservedRootPath,
		canonicalRootPath:      mf.CanonicalRootPath,
		contentID:              mf.ContentID,
		filePath:               mf.FilePath,
		fileSize:               mf.FileSize,
		fileModifiedAt:         mf.FileModifiedAt,
		presentationKind:       mf.PresentationKind,
		presentationPartTotal:  mf.PresentationPartTotal,
		editionKey:             mf.EditionKey,
		baseType:               facts.BaseType,
		codecVideo:             facts.CodecVideo,
		codecAudio:             facts.CodecAudio,
		hasVideoTracks:         facts.HasVideoTracks,
		hasAudioTracks:         facts.HasAudioTracks,
		hasNonImageVideoTracks: facts.HasNonImageVideoTracks,
		hasChapters:            len(mf.Chapters) > 0,
		audioDetailsVersion:    audioVer,
	}
}

func TestAudiobookSkipFilesUnchangedParity(t *testing.T) {
	baseTime := time.Date(2026, 6, 1, 12, 0, 0, 123456000, time.UTC)
	truncated := normalizeFileModifiedAt(baseTime)
	otherTime := truncated.Add(time.Second)
	validDetails := &models.AudioFileDetails{Version: models.AudioFileDetailsVersion}
	oneChapter := []models.MediaChapter{{Index: 0, Title: "Part 1", EndSeconds: 60}}

	part := func(path string, size int64, mod *time.Time) *models.MediaFile {
		return &models.MediaFile{
			FilePath:       path,
			FileSize:       size,
			FileModifiedAt: mod,
			BaseType:       "audiobook",
			CodecAudio:     "mp3",
			AudioDetails:   validDetails,
			Chapters:       oneChapter,
		}
	}

	cases := []struct {
		name     string
		existing []*models.MediaFile
		onDisk   []audiobookDiskFile
		want     bool
	}{
		{
			name: "unchanged single file without chapters",
			existing: func() []*models.MediaFile {
				f := part("/lib/book/a.m4b", 100, &truncated)
				f.Chapters = nil
				return []*models.MediaFile{f}
			}(),
			onDisk: []audiobookDiskFile{{Path: "/lib/book/a.m4b", Size: 100, ModTime: baseTime.Add(500 * time.Nanosecond)}},
			want:   true,
		},
		{
			name:     "unchanged multipart with chapters",
			existing: []*models.MediaFile{part("/lib/book/01.mp3", 10, &truncated), part("/lib/book/02.mp3", 20, &truncated)},
			onDisk:   []audiobookDiskFile{{Path: "/lib/book/01.mp3", Size: 10, ModTime: truncated}, {Path: "/lib/book/02.mp3", Size: 20, ModTime: truncated}},
			want:     true,
		},
		{
			name:     "modified part size",
			existing: []*models.MediaFile{part("/lib/book/01.mp3", 10, &truncated), part("/lib/book/02.mp3", 20, &truncated)},
			onDisk:   []audiobookDiskFile{{Path: "/lib/book/01.mp3", Size: 10, ModTime: truncated}, {Path: "/lib/book/02.mp3", Size: 21, ModTime: truncated}},
			want:     false,
		},
		{
			name:     "modified part mtime",
			existing: []*models.MediaFile{part("/lib/book/01.mp3", 10, &truncated), part("/lib/book/02.mp3", 20, &truncated)},
			onDisk:   []audiobookDiskFile{{Path: "/lib/book/01.mp3", Size: 10, ModTime: truncated}, {Path: "/lib/book/02.mp3", Size: 20, ModTime: otherTime}},
			want:     false,
		},
		{
			name:     "deleted part on disk",
			existing: []*models.MediaFile{part("/lib/book/01.mp3", 10, &truncated), part("/lib/book/02.mp3", 20, &truncated)},
			onDisk:   []audiobookDiskFile{{Path: "/lib/book/01.mp3", Size: 10, ModTime: truncated}},
			want:     false,
		},
		{
			name:     "added part on disk",
			existing: []*models.MediaFile{part("/lib/book/01.mp3", 10, &truncated)},
			onDisk:   []audiobookDiskFile{{Path: "/lib/book/01.mp3", Size: 10, ModTime: truncated}, {Path: "/lib/book/02.mp3", Size: 20, ModTime: truncated}},
			want:     false,
		},
		{
			name:     "renamed part path",
			existing: []*models.MediaFile{part("/lib/book/01.mp3", 10, &truncated)},
			onDisk:   []audiobookDiskFile{{Path: "/lib/book/02.mp3", Size: 10, ModTime: truncated}},
			want:     false,
		},
		{
			name:     "nil modified_at",
			existing: []*models.MediaFile{part("/lib/book/a.m4b", 10, nil)},
			onDisk:   []audiobookDiskFile{{Path: "/lib/book/a.m4b", Size: 10, ModTime: truncated}},
			want:     false,
		},
		{
			name: "missing audio details",
			existing: func() []*models.MediaFile {
				f := part("/lib/book/a.m4b", 10, &truncated)
				f.AudioDetails = nil
				return []*models.MediaFile{f}
			}(),
			onDisk: []audiobookDiskFile{{Path: "/lib/book/a.m4b", Size: 10, ModTime: truncated}},
			want:   false,
		},
		{
			name: "outdated audio details version",
			existing: func() []*models.MediaFile {
				f := part("/lib/book/a.m4b", 10, &truncated)
				f.AudioDetails = &models.AudioFileDetails{Version: models.AudioFileDetailsVersion - 1}
				return []*models.MediaFile{f}
			}(),
			onDisk: []audiobookDiskFile{{Path: "/lib/book/a.m4b", Size: 10, ModTime: truncated}},
			want:   false,
		},
		{
			name: "multipart part missing chapters",
			existing: func() []*models.MediaFile {
				p1 := part("/lib/book/01.mp3", 10, &truncated)
				p2 := part("/lib/book/02.mp3", 20, &truncated)
				p2.Chapters = nil
				return []*models.MediaFile{p1, p2}
			}(),
			onDisk: []audiobookDiskFile{{Path: "/lib/book/01.mp3", Size: 10, ModTime: truncated}, {Path: "/lib/book/02.mp3", Size: 20, ModTime: truncated}},
			want:   false,
		},
		{
			name: "legacy attached picture via codec_video only",
			existing: func() []*models.MediaFile {
				f := part("/lib/book/a.mp3", 10, &truncated)
				f.CodecVideo = "mjpeg"
				return []*models.MediaFile{f}
			}(),
			onDisk: []audiobookDiskFile{{Path: "/lib/book/a.mp3", Size: 10, ModTime: truncated}},
			want:   false,
		},
		{
			name: "legacy attached picture via image video_tracks",
			existing: func() []*models.MediaFile {
				f := part("/lib/book/a.mp3", 10, &truncated)
				f.CodecAudio = ""
				f.AudioTracks = []models.AudioTrack{{Codec: "aac"}}
				f.VideoTracks = []models.VideoTrack{{Codec: " PNG "}}
				return []*models.MediaFile{f}
			}(),
			onDisk: []audiobookDiskFile{{Path: "/lib/book/a.mp3", Size: 10, ModTime: truncated}},
			want:   false,
		},
		{
			name: "real video track alongside cover art is not legacy attached picture",
			existing: func() []*models.MediaFile {
				f := part("/lib/book/a.m4b", 10, &truncated)
				f.VideoTracks = []models.VideoTrack{{Codec: "mjpeg"}, {Codec: "h264"}}
				return []*models.MediaFile{f}
			}(),
			onDisk: []audiobookDiskFile{{Path: "/lib/book/a.m4b", Size: 10, ModTime: truncated}},
			want:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			scalar := make([]audiobookSkipFile, len(tc.existing))
			for i, mf := range tc.existing {
				scalar[i] = skipFileFromMediaFile(mf)
			}
			gotFull := audiobookFolderUnchanged(tc.existing, tc.onDisk)
			gotScalar := audiobookSkipFilesUnchanged(scalar, tc.onDisk)
			if gotFull != tc.want || gotScalar != gotFull {
				t.Fatalf("audiobookFolderUnchanged=%t, audiobookSkipFilesUnchanged=%t, want %t", gotFull, gotScalar, tc.want)
			}
		})
	}
}

func TestAudiobookFullFilesMatchSkip(t *testing.T) {
	ts := normalizeFileModifiedAt(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	validDetails := &models.AudioFileDetails{Version: models.AudioFileDetailsVersion}
	oneChapter := []models.MediaChapter{{Index: 0, Title: "Ch 1", EndSeconds: 60}}

	single := func() *models.MediaFile {
		return &models.MediaFile{
			ContentID:         "item-1",
			CanonicalRootPath: "/phys/book",
			FilePath:          "/lib/book/a.m4b",
			FileSize:          10,
			FileModifiedAt:    &ts,
			AudioDetails:      validDetails,
		}
	}
	multi := func() []*models.MediaFile {
		return []*models.MediaFile{
			{
				ContentID:             "item-2",
				CanonicalRootPath:     "/phys/multi",
				FilePath:              "/lib/multi/01.mp3",
				FileSize:              10,
				FileModifiedAt:        &ts,
				AudioDetails:          validDetails,
				Chapters:              oneChapter,
				PresentationKind:      audiobookMultipartKind,
				PresentationPartTotal: 2,
			},
			{
				ContentID:             "item-2",
				CanonicalRootPath:     "/phys/multi",
				FilePath:              "/lib/multi/02.mp3",
				FileSize:              20,
				FileModifiedAt:        &ts,
				AudioDetails:          validDetails,
				Chapters:              oneChapter,
				PresentationKind:      audiobookMultipartKind,
				PresentationPartTotal: 2,
			},
		}
	}
	singleDisk := []audiobookDiskFile{{Path: "/lib/book/a.m4b", Size: 10, ModTime: ts}}
	multiDisk := []audiobookDiskFile{
		{Path: "/lib/multi/01.mp3", Size: 10, ModTime: ts},
		{Path: "/lib/multi/02.mp3", Size: 20, ModTime: ts},
	}

	if !audiobookFullFilesMatchSkip([]*models.MediaFile{single()}, "/phys/book", "item-1", singleDisk) {
		t.Error("valid single-file book rejected")
	}
	if !audiobookFullFilesMatchSkip(multi(), "/phys/multi", "item-2", multiDisk) {
		t.Error("valid multipart book rejected")
	}
	withPresentation := single()
	withPresentation.PresentationKind = audiobookMultipartKind
	if audiobookFullFilesMatchSkip([]*models.MediaFile{withPresentation}, "/phys/book", "item-1", singleDisk) {
		t.Error("single-file book with stale presentation_kind accepted")
	}
	withEdition := single()
	withEdition.EditionKey = "abridged"
	if audiobookFullFilesMatchSkip([]*models.MediaFile{withEdition}, "/phys/book", "item-1", singleDisk) {
		t.Error("single-file book with stale edition_key accepted")
	}
	badTotal := multi()
	badTotal[1].PresentationPartTotal = 3
	if audiobookFullFilesMatchSkip(badTotal, "/phys/multi", "item-2", multiDisk) {
		t.Error("multipart book with stale presentation_part_total accepted")
	}
	fragmented := multi()
	fragmented[1].ContentID = "item-other"
	if audiobookFullFilesMatchSkip(fragmented, "/phys/multi", "item-2", multiDisk) {
		t.Error("fragmented multipart book accepted")
	}
	movedCanon := single()
	movedCanon.CanonicalRootPath = "/phys/other"
	if audiobookFullFilesMatchSkip([]*models.MediaFile{movedCanon}, "/phys/book", "item-1", singleDisk) {
		t.Error("canonical root mismatch accepted")
	}
}
