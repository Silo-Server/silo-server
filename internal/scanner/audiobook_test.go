package scanner

import (
	"os"
	"path/filepath"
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

// Libation and tone write the position in the series to "part". Every tag that
// gave a position before still wins over it, and text without a number leaves the
// position to the folder.
func TestAudiobookSeriesPositionFromPartTag(t *testing.T) {
	for _, tc := range []struct {
		name string
		tags map[string]string
		want string
	}{
		{"part alone", map[string]string{"series": "Saga", "part": "1.5"}, "1.5"},
		{"series-part wins", map[string]string{"series": "Saga", "part": "7", "series-part": "2"}, "2"},
		{"grouping wins", map[string]string{"series": "Saga", "part": "7", "grouping": "Saga #2"}, "#2"},
		{"no number", map[string]string{"series": "Saga", "part": "Prologue"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var book parsedAudiobook
			book.populateFromTags(tc.tags)
			if book.SeriesPosition != tc.want {
				t.Errorf("SeriesPosition = %q, want %q", book.SeriesPosition, tc.want)
			}
		})
	}
}

// A "part" tag that counts a book's files is not its place in the series; one
// that every file repeats is.
func TestAudiobookPartTagAcrossFiles(t *testing.T) {
	ffprobe := filepath.Join(t.TempDir(), "ffprobe")
	writeFakeTool(t, ffprobe, `#!/bin/sh
for f; do :; done
part=6
case "$f" in */counted/01.mp3) part=1 ;; */counted/02.mp3) part=2 ;; esac
echo '{"format":{"format_name":"mp3","duration":"60","tags":{"series":"Saga","part":"'$part'"}},"streams":[{"index":0,"codec_type":"audio","codec_name":"mp3","channels":2}]}'
`)
	for folder, want := range map[string]string{"counted": "", "repeated": "6"} {
		dir := filepath.Join(t.TempDir(), folder)
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		files := []string{filepath.Join(dir, "01.mp3"), filepath.Join(dir, "02.mp3")}
		for _, file := range files {
			if err := os.WriteFile(file, []byte("audio"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		book, err := parseAudiobookParts(t.Context(), ffprobe, dir, files)
		if err != nil {
			t.Fatal(err)
		}
		if book.SeriesPosition != want {
			t.Errorf("%s: SeriesPosition = %q, want %q", folder, book.SeriesPosition, want)
		}
	}
}

func TestAudiobookSkipFilesMatch(t *testing.T) {
	baseTime := time.Date(2026, 6, 1, 12, 0, 0, 123456000, time.UTC)
	truncated := normalizeFileModifiedAt(baseTime)
	otherTime := truncated.Add(time.Second)
	validDetails := &models.AudioFileDetails{Version: models.AudioFileDetailsVersion}
	oneChapter := []models.MediaChapter{{Index: 0, Title: "Part 1", EndSeconds: 60}}

	const phys = "/phys/book"
	single := func(mut func(*models.MediaFile)) []audiobookSkipFile {
		mf := &models.MediaFile{
			ContentID:         "item-1",
			CanonicalRootPath: phys,
			FilePath:          "/lib/book/a.m4b",
			FileSize:          100,
			FileModifiedAt:    &truncated,
			BaseType:          "audiobook",
			CodecAudio:        "mp3",
			AudioDetails:      validDetails,
		}
		if mut != nil {
			mut(mf)
		}
		return []audiobookSkipFile{skipFileFromMediaFile(mf)}
	}
	multi := func(mut func([]*models.MediaFile)) []audiobookSkipFile {
		parts := []*models.MediaFile{
			{
				ContentID:             "item-2",
				CanonicalRootPath:     phys,
				FilePath:              "/lib/book/01.mp3",
				FileSize:              10,
				FileModifiedAt:        &truncated,
				BaseType:              "audiobook",
				CodecAudio:            "mp3",
				AudioDetails:          validDetails,
				Chapters:              oneChapter,
				PresentationKind:      audiobookMultipartKind,
				PresentationPartTotal: 2,
			},
			{
				ContentID:             "item-2",
				CanonicalRootPath:     phys,
				FilePath:              "/lib/book/02.mp3",
				FileSize:              20,
				FileModifiedAt:        &truncated,
				BaseType:              "audiobook",
				CodecAudio:            "mp3",
				AudioDetails:          validDetails,
				Chapters:              oneChapter,
				PresentationKind:      audiobookMultipartKind,
				PresentationPartTotal: 2,
			},
		}
		if mut != nil {
			mut(parts)
		}
		return []audiobookSkipFile{skipFileFromMediaFile(parts[0]), skipFileFromMediaFile(parts[1])}
	}
	singleDisk := []audiobookDiskFile{{Path: "/lib/book/a.m4b", Size: 100, ModTime: baseTime.Add(500 * time.Nanosecond)}}
	multiDisk := []audiobookDiskFile{
		{Path: "/lib/book/01.mp3", Size: 10, ModTime: truncated},
		{Path: "/lib/book/02.mp3", Size: 20, ModTime: truncated},
	}

	cases := []struct {
		name     string
		existing []audiobookSkipFile
		onDisk   []audiobookDiskFile
		wantID   string
		wantOK   bool
	}{
		{name: "unchanged single file without chapters", existing: single(nil), onDisk: singleDisk, wantID: "item-1", wantOK: true},
		{name: "unchanged multipart with chapters", existing: multi(nil), onDisk: multiDisk, wantID: "item-2", wantOK: true},
		{name: "empty existing", existing: nil, onDisk: singleDisk},
		{name: "modified part size", existing: multi(nil), onDisk: []audiobookDiskFile{multiDisk[0], {Path: "/lib/book/02.mp3", Size: 21, ModTime: truncated}}},
		{name: "modified part mtime", existing: multi(nil), onDisk: []audiobookDiskFile{multiDisk[0], {Path: "/lib/book/02.mp3", Size: 20, ModTime: otherTime}}},
		{name: "deleted part on disk", existing: multi(nil), onDisk: multiDisk[:1]},
		{name: "added part on disk", existing: single(nil), onDisk: []audiobookDiskFile{singleDisk[0], {Path: "/lib/book/b.m4b", Size: 10, ModTime: truncated}}},
		{name: "renamed part path", existing: single(nil), onDisk: []audiobookDiskFile{{Path: "/lib/book/b.m4b", Size: 100, ModTime: truncated}}},
		{name: "nil modified_at", existing: single(func(f *models.MediaFile) { f.FileModifiedAt = nil }), onDisk: singleDisk},
		{name: "missing audio details", existing: single(func(f *models.MediaFile) { f.AudioDetails = nil }), onDisk: singleDisk},
		{name: "outdated audio details version", existing: single(func(f *models.MediaFile) {
			f.AudioDetails = &models.AudioFileDetails{Version: models.AudioFileDetailsVersion - 1}
		}), onDisk: singleDisk},
		{name: "multipart part missing chapters", existing: multi(func(p []*models.MediaFile) { p[1].Chapters = nil }), onDisk: multiDisk},
		{name: "legacy attached picture via codec_video only", existing: single(func(f *models.MediaFile) { f.CodecVideo = "mjpeg" }), onDisk: singleDisk},
		{name: "legacy attached picture via image video_tracks", existing: single(func(f *models.MediaFile) {
			f.CodecAudio = ""
			f.AudioTracks = []models.AudioTrack{{Codec: "aac"}}
			f.VideoTracks = []models.VideoTrack{{Codec: " PNG "}}
		}), onDisk: singleDisk},
		{name: "real video track alongside cover art is not legacy attached picture", existing: single(func(f *models.MediaFile) {
			f.VideoTracks = []models.VideoTrack{{Codec: "mjpeg"}, {Codec: "h264"}}
		}), onDisk: singleDisk, wantID: "item-1", wantOK: true},
		{name: "malformed JSONB forces reprobe", existing: func() []audiobookSkipFile {
			files := single(nil)
			files[0].malformedJSONB = true
			return files
		}(), onDisk: singleDisk},
		{name: "single file with stale presentation_kind", existing: single(func(f *models.MediaFile) { f.PresentationKind = audiobookMultipartKind }), onDisk: singleDisk},
		{name: "single file with stale edition_key", existing: single(func(f *models.MediaFile) { f.EditionKey = "abridged" }), onDisk: singleDisk},
		{name: "multipart with wrong presentation_kind", existing: multi(func(p []*models.MediaFile) { p[0].PresentationKind = "" }), onDisk: multiDisk},
		{name: "multipart with stale presentation_part_total", existing: multi(func(p []*models.MediaFile) { p[1].PresentationPartTotal = 3 }), onDisk: multiDisk},
		{name: "empty content_id", existing: single(func(f *models.MediaFile) { f.ContentID = "" }), onDisk: singleDisk},
		{name: "fragmented multipart content_id", existing: multi(func(p []*models.MediaFile) { p[1].ContentID = "item-other" }), onDisk: multiDisk},
		{name: "canonical root mismatch", existing: single(func(f *models.MediaFile) { f.CanonicalRootPath = "/phys/other" }), onDisk: singleDisk},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotID, gotOK := audiobookSkipFilesMatch(tc.existing, phys, tc.onDisk)
			if gotOK != tc.wantOK || gotID != tc.wantID {
				t.Fatalf("audiobookSkipFilesMatch() = (%q, %t), want (%q, %t)", gotID, gotOK, tc.wantID, tc.wantOK)
			}
		})
	}
}
