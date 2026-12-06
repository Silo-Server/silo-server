package abs

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

// fidelityStore serves books whose files live under a temporary library
// folder, so the item routes read real paths.
type fidelityStore struct {
	noopMediaStore
	lib   AudiobookLibrary
	items map[string]*models.MediaItem
	files map[string][]*models.MediaFile
}

func (s *fidelityStore) ListAudiobookLibraries(context.Context, catalog.AccessFilter) ([]AudiobookLibrary, error) {
	return []AudiobookLibrary{s.lib}, nil
}

func (s *fidelityStore) GetAudiobookByID(_ context.Context, id string, _ catalog.AccessFilter) (*models.MediaItem, error) {
	return s.items[id], nil
}

func (s *fidelityStore) GetAudiobooksByIDs(_ context.Context, ids []string, _ catalog.AccessFilter) (map[string]*models.MediaItem, error) {
	out := map[string]*models.MediaItem{}
	for _, id := range ids {
		if it := s.items[id]; it != nil {
			out[id] = it
		}
	}
	return out, nil
}

func (s *fidelityStore) GetMediaFiles(_ context.Context, id string, _ catalog.AccessFilter) ([]*models.MediaFile, error) {
	return s.files[id], nil
}

func (s *fidelityStore) ListAudiobooks(context.Context, int64, int, int, catalog.AccessFilter, ItemsQuery) ([]*models.MediaItem, int, error) {
	out := []*models.MediaItem{s.items["disc"], s.items["loose"]}
	return out, len(out), nil
}

func writeFixture(t *testing.T, path string, size int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, bytes.Repeat([]byte{1}, size), 0o644); err != nil {
		t.Fatal(err)
	}
}

// newFidelityHandler builds a library with two books: "disc", a two-disc
// book whose parts share file names, with a cover image and an OPF file in
// its folder; and "loose", a single file in the library root with no cover.
func newFidelityHandler(t *testing.T) (*Handler, string) {
	t.Helper()
	libRoot := t.TempDir()
	book := filepath.Join(libRoot, "Ada Lab", "The Disc Book")
	cd1 := filepath.Join(book, "CD1", "01 - Part.mp3")
	cd2 := filepath.Join(book, "CD2", "01 - Part.mp3")
	loose := filepath.Join(libRoot, "Loose Book.mp3")
	writeFixture(t, cd1, 100)
	writeFixture(t, cd2, 200)
	writeFixture(t, filepath.Join(book, "cover.jpg"), 30)
	writeFixture(t, filepath.Join(book, "metadata.opf"), 5)
	writeFixture(t, filepath.Join(book, ".DS_Store"), 5)
	writeFixture(t, loose, 50)

	mtime := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	added := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	part := func(path string, size int64, idx int, title string) *models.MediaFile {
		return &models.MediaFile{
			ID: idx, ContentID: "disc", MediaFolderID: 7, ObservedRootPath: book, FilePath: path,
			FileSize: size, FileModifiedAt: &mtime, CodecAudio: "mp3", Container: "mp3",
			AudioChannels: 1, Bitrate: 64, Duration: 40, PreciseDuration: 40.25,
			AudioDetails: &models.AudioFileDetails{
				Format: "MP2/3 (MPEG audio layer 2/3)", BitRate: 64000, TimeBase: "1/14112000",
				ChannelLayout: "mono", Tags: map[string]string{"title": title, "track": "1/2", "album": "The Disc Book"},
			},
			Chapters: []models.MediaChapter{{Title: "01 - Part", EndSeconds: 40.25}},
		}
	}
	store := &fidelityStore{
		lib: AudiobookLibrary{ID: 7, Name: "Books", Folders: []AudiobookLibraryFolder{{ID: 3, Path: libRoot}}},
		items: map[string]*models.MediaItem{
			"disc": {
				ContentID: "disc", Type: "audiobook", Title: "The Disc Book", PosterPath: "local/audiobooks/disc/poster",
				AddedAt: &added, UpdatedAt: added,
				AudiobookFiles: &models.AudiobookFileStats{
					RootPath: book, MediaFolderID: 7, NumFiles: 2, Size: 300, NumChapters: 2,
					NewestModifiedAt: mtime, OldestModifiedAt: mtime, ScannedAt: added,
				},
				AudiobookDurationSeconds: 80.5,
			},
			"loose": {
				ContentID: "loose", Type: "audiobook", Title: "Loose Book", AddedAt: &added, UpdatedAt: added,
				AudiobookFiles: &models.AudiobookFileStats{
					RootPath: loose, RootIsFile: true, MediaFolderID: 7, NumFiles: 1, Size: 50,
				},
				AudiobookDurationSeconds: 45,
			},
		},
		files: map[string][]*models.MediaFile{
			"disc": {part(cd1, 100, 1, "Disc one"), part(cd2, 200, 2, "Disc two")},
			"loose": {{
				ID: 3, ContentID: "loose", MediaFolderID: 7, ObservedRootPath: loose, FilePath: loose,
				FileSize: 50, FileModifiedAt: &mtime, CodecAudio: "mp3", AudioChannels: 2, Duration: 45,
			}},
		},
	}
	return New(Dependencies{MediaStore: store}), libRoot
}

func serveItemRoute(t *testing.T, h *Handler, method, target string, params map[string]string, fn http.HandlerFunc) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, nil)
	rctx := chi.NewRouteContext()
	for k, v := range params {
		rctx.URLParams.Add(k, v)
	}
	ctx := context.WithValue(req.Context(), chi.RouteCtxKey, rctx)
	ctx = context.WithValue(ctx, ctxKey{}, ctxAuth{UserID: "1"})
	rec := httptest.NewRecorder()
	fn(rec, req.WithContext(ctx))
	return rec
}

func decodeObject(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return out
}

// The expanded item carries what ABS clients download and play from: disc
// subfolders in each part's relPath (the Android app overwrites same-named
// parts without them), the folder's other files, real counts and sizes,
// fractional durations, and null for metadata the book does not have.
func TestItemDetailExpandedMatchesABS(t *testing.T) {
	h, libRoot := newFidelityHandler(t)
	item := decodeObject(t, serveItemRoute(t, h, http.MethodGet, "/api/items/disc?expanded=1", map[string]string{"id": "disc"}, h.handleItem))
	book := filepath.ToSlash(filepath.Join(libRoot, "Ada Lab", "The Disc Book"))
	if item["path"] != book || item["relPath"] != "Ada Lab/The Disc Book" || item["isFile"] != false || item["folderId"] != "3" {
		t.Errorf("item paths = %v %v %v %v", item["path"], item["relPath"], item["isFile"], item["folderId"])
	}
	media := item["media"].(map[string]any)
	checkDiscTracks(t, media)
	checkDiscLibraryFiles(t, item, book)
	checkUntaggedMetadata(t, media)

	// Without expanded=1, ABS sends toOldJSON: no counts and no tracks.
	old := decodeObject(t, serveItemRoute(t, h, http.MethodGet, "/api/items/disc", map[string]string{"id": "disc"}, h.handleItem))
	if _, ok := old["numFiles"]; ok {
		t.Error("unexpanded item has numFiles")
	}
	if _, ok := old["media"].(map[string]any)["tracks"]; ok {
		t.Error("unexpanded item has media.tracks")
	}
}

func checkDiscTracks(t *testing.T, media map[string]any) {
	t.Helper()
	tracks := media["tracks"].([]any)
	if len(tracks) != 2 {
		t.Fatalf("tracks = %d, want 2", len(tracks))
	}
	t1, t2 := tracks[0].(map[string]any), tracks[1].(map[string]any)
	rel1 := t1["metadata"].(map[string]any)["relPath"]
	rel2 := t2["metadata"].(map[string]any)["relPath"]
	if rel1 != "CD1/01 - Part.mp3" || rel2 != "CD2/01 - Part.mp3" || t1["ino"] == t2["ino"] {
		t.Errorf("parts relPath %v, %v; inos %v, %v: want disc folders kept and distinct inos", rel1, rel2, t1["ino"], t2["ino"])
	}
	if t2["startOffset"] != 40.25 || media["duration"] != 80.5 {
		t.Errorf("startOffset %v, duration %v: want fractional seconds", t2["startOffset"], media["duration"])
	}
	if t1["contentUrl"] != "/api/items/disc/file/"+t1["ino"].(string) {
		t.Errorf("contentUrl = %v", t1["contentUrl"])
	}
	if t1["channelLayout"] != "mono" || t1["format"] != "MP2/3 (MPEG audio layer 2/3)" || t1["discNumFromFilename"] != 1.0 || t1["trackNumFromMeta"] != 1.0 {
		t.Errorf("audio details = %v %v %v %v", t1["channelLayout"], t1["format"], t1["discNumFromFilename"], t1["trackNumFromMeta"])
	}
	// Multi-file chapters take the parts' title tags, as ABS does when each
	// part has a distinct one.
	chapters := media["chapters"].([]any)
	if len(chapters) != 2 || chapters[1].(map[string]any)["title"] != "Disc two" || chapters[1].(map[string]any)["start"] != 40.25 {
		t.Errorf("chapters = %v", chapters)
	}
	if media["numTracks"] != 2.0 || media["numAudioFiles"] != 2.0 || media["numChapters"] != 2.0 || media["size"] != 300.0 {
		t.Errorf("media counts = %v %v %v %v", media["numTracks"], media["numAudioFiles"], media["numChapters"], media["size"])
	}
}

// checkDiscLibraryFiles: both parts, the cover and the OPF are library
// files, never the dot file, and the cover image is the coverPath.
func checkDiscLibraryFiles(t *testing.T, item map[string]any, book string) {
	t.Helper()
	if item["numFiles"] != 4.0 || item["size"] != 335.0 {
		t.Errorf("numFiles %v size %v, want 4 and 335", item["numFiles"], item["size"])
	}
	types := map[string]string{}
	for _, lf := range item["libraryFiles"].([]any) {
		m := lf.(map[string]any)
		types[m["metadata"].(map[string]any)["relPath"].(string)] = m["fileType"].(string)
		if m["isSupplementary"] != nil {
			t.Errorf("isSupplementary = %v, want null", m["isSupplementary"])
		}
	}
	if types["cover.jpg"] != "image" || types["metadata.opf"] != "metadata" || types["CD2/01 - Part.mp3"] != "audio" || len(types) != 4 {
		t.Errorf("libraryFiles = %v", types)
	}
	if cp := item["media"].(map[string]any)["coverPath"]; cp != book+"/cover.jpg" {
		t.Errorf("coverPath = %v, want the folder's cover image", cp)
	}
}

func checkUntaggedMetadata(t *testing.T, media map[string]any) {
	t.Helper()
	md := media["metadata"].(map[string]any)
	for _, key := range []string{"subtitle", "publishedYear", "publishedDate", "publisher", "isbn", "asin", "language", "description", "descriptionPlain"} {
		if v, ok := md[key]; !ok || v != nil {
			t.Errorf("metadata.%s = %#v (present %v), want null", key, v, ok)
		}
	}
	if md["titleIgnorePrefix"] != "Disc Book, The" {
		t.Errorf("titleIgnorePrefix = %v", md["titleIgnorePrefix"])
	}
	if _, ok := md["tags"]; ok {
		t.Error("metadata.tags is not an ABS key")
	}
	if _, ok := media["ebookFormat"]; ok {
		t.Error("ebookFormat is sent only for a book with an ebook")
	}
}

// A book without a cover reports coverPath null in lists and in its detail,
// so clients show a placeholder instead of fetching a cover that 404s (the
// Android app's download stalled on it). A loose file is its own root.
func TestItemWithoutCoverHasNullCoverPath(t *testing.T) {
	h, _ := newFidelityHandler(t)
	list := decodeObject(t, serveItemRoute(t, h, http.MethodGet, "/api/libraries/7/items?minified=1&limit=10", map[string]string{"libraryId": "7"}, h.handleLibraryItems))
	results := list["results"].([]any)
	byID := map[string]map[string]any{}
	for _, r := range results {
		m := r.(map[string]any)
		byID[m["id"].(string)] = m
	}
	loose, disc := byID["loose"], byID["disc"]
	if loose == nil || disc == nil {
		t.Fatalf("results = %v", results)
	}
	if cp, ok := loose["media"].(map[string]any)["coverPath"]; !ok || cp != nil {
		t.Errorf("loose coverPath = %#v, want null", cp)
	}
	if loose["isFile"] != true || loose["relPath"] != "Loose Book.mp3" {
		t.Errorf("loose isFile %v relPath %v", loose["isFile"], loose["relPath"])
	}
	dm := disc["media"].(map[string]any)
	if dm["coverPath"] == nil || dm["numTracks"] != 2.0 || dm["numChapters"] != 2.0 || disc["size"] != 300.0 || disc["numFiles"] != 2.0 {
		t.Errorf("disc list entry = %v", disc)
	}

	detail := decodeObject(t, serveItemRoute(t, h, http.MethodGet, "/api/items/loose?expanded=1", map[string]string{"id": "loose"}, h.handleItem))
	if cp := detail["media"].(map[string]any)["coverPath"]; cp != nil {
		t.Errorf("loose detail coverPath = %v, want null", cp)
	}
	if detail["ino"] != detail["libraryFiles"].([]any)[0].(map[string]any)["ino"] {
		t.Error("a loose file's item ino is its file's ino, as in ABS")
	}
}

// The file route serves a folder file named by the ino libraryFiles gives it,
// and still accepts the position-based inos earlier builds sent for parts.
func TestFileRouteServesLibraryFilesByIno(t *testing.T) {
	h, libRoot := newFidelityHandler(t)
	cover := filepath.Join(libRoot, "Ada Lab", "The Disc Book", "cover.jpg")
	rec := serveItemRoute(t, h, http.MethodGet, "/api/items/disc/file/x", map[string]string{"libraryItemId": "disc", "ino": inoForPath(cover)}, h.handleFileStream)
	if rec.Code != http.StatusOK || rec.Body.Len() != 30 || rec.Header().Get("Content-Type") != "image/jpeg" {
		t.Errorf("cover via ino: %d, %d bytes, %q", rec.Code, rec.Body.Len(), rec.Header().Get("Content-Type"))
	}
	rec = serveItemRoute(t, h, http.MethodGet, "/api/items/disc/file/x", map[string]string{"libraryItemId": "disc", "ino": trackInoFor("disc", 1)}, h.handleFileStream)
	if rec.Code != http.StatusOK || rec.Body.Len() != 200 {
		t.Errorf("legacy ino: %d, %d bytes", rec.Code, rec.Body.Len())
	}
	rec = serveItemRoute(t, h, http.MethodGet, "/api/items/disc/file/x", map[string]string{"libraryItemId": "disc", "ino": "999999"}, h.handleFileStream)
	if rec.Code != http.StatusNotFound || rec.Body.String() != "Not Found" {
		t.Errorf("unknown ino: %d %q", rec.Code, rec.Body.String())
	}
}

// allowDownloads lets every account download.
type allowDownloads struct{}

func (allowDownloads) CheckDownloadAllowed(context.Context, int) error { return nil }
func (allowDownloads) ServeDirect(context.Context, http.ResponseWriter, *http.Request, int, int, string, catalog.AccessFilter) error {
	return nil
}

// GET /api/items/{id}/download zips the book folder with its disc folders,
// and refuses an account that may not download.
func TestItemDownloadZipsTheBookFolder(t *testing.T) {
	h, _ := newFidelityHandler(t)
	rec := serveItemRoute(t, h, http.MethodGet, "/api/items/disc/download", map[string]string{"id": "disc"}, h.handleItemDownload)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("without download permission: %d", rec.Code)
	}
	h.SetDownloads(allowDownloads{})
	rec = serveItemRoute(t, h, http.MethodGet, "/api/items/disc/download", map[string]string{"id": "disc"}, h.handleItemDownload)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Disposition") != `attachment; filename="The Disc Book.zip"` {
		t.Fatalf("download: %d %q", rec.Code, rec.Header().Get("Content-Disposition"))
	}
	zr, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range zr.File {
		names = append(names, f.Name)
	}
	want := []string{"CD1/", "CD1/01 - Part.mp3", "CD2/", "CD2/01 - Part.mp3", "cover.jpg", "metadata.opf"}
	if !slices.Equal(names, want) {
		t.Errorf("zip entries = %v, want %v", names, want)
	}
}

// Each format's ffprobe output, captured from a real file, reaches the ABS
// audio file exactly as Audiobookshelf 2.38 reported that file
// (testdata/probe/<format>.abs.json): meta tags from the format's tags, or
// from the audio stream's when the format has none (Opus); the stream's
// channel layout as is, null when ffprobe names none (WAV); the stream's
// language; the attached picture's codec (M4B); and track and disc numbers
// from the tags and from the file name and disc folder (MP3).
//
// The last row reads a track number from a file name the way ABS does: it
// removes the title and the year the book's path gives, not the tags' title.
func TestAudioFileProbeDetailsMatchABS(t *testing.T) {
	// The stub ffprobe prints the file it is asked to probe, a captured output.
	ffprobe := filepath.Join(t.TempDir(), "ffprobe")
	syscall.ForkLock.Lock() // see scanner's writeFakeTool
	err := os.WriteFile(ffprobe, []byte("#!/bin/sh\nfor last; do :; done\ncat \"$last\"\n"), 0o755)
	syscall.ForkLock.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	fromFile := func(name string) map[string]any {
		var want map[string]any
		b, err := os.ReadFile(filepath.Join("testdata", "probe", name))
		if err == nil {
			err = json.Unmarshal(b, &want)
		}
		if err != nil {
			t.Fatal(err)
		}
		return want
	}
	cases := []struct {
		format, book, file string
		want               map[string]any
	}{
		{"mp3", "Ada Lab/Lab Saga/Lab Saga 2 - The Disc Book", "CD2/01 - Part 1.mp3", fromFile("mp3.abs.json")},
		{"m4b", "Ada Lab/Lab Saga/Lab Saga 1 - The Chaptered Book", "The Chaptered Book.m4b", fromFile("m4b.abs.json")},
		{"m4a", "M4A Author/The M4A Book", "The M4A Book.m4a", fromFile("m4a.abs.json")},
		{"flac", "Lab Anthology/The FLAC Book", "01.flac", fromFile("flac.abs.json")},
		{"opus", "Opus Author/The Opus Book", "The Opus Book.opus", fromFile("opus.abs.json")},
		{"wav", "Wave Author/The WAV Book", "The WAV Book.wav", fromFile("wav.abs.json")},
		{"aac", "AAC Author/The ADTS Book", "The ADTS Book.aac", fromFile("aac.abs.json")},
		{"mp3", "Ada Lab/1999 - 1984", "1999 - 1984 - 07.mp3", map[string]any{"trackNumFromFilename": 7.0, "discNumFromFilename": nil}},
	}
	const libRoot = "/library"
	lib := AudiobookLibrary{ID: 7, Folders: []AudiobookLibraryFolder{{ID: 3, Path: libRoot}}}
	added := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range cases {
		t.Run(tc.format+" "+tc.file, func(t *testing.T) {
			fixture, err := filepath.Abs(filepath.Join("testdata", "probe", tc.format+".ffprobe.json"))
			if err != nil {
				t.Fatal(err)
			}
			probed, err := scanner.ProbeFile(t.Context(), ffprobe, fixture)
			if err != nil {
				t.Fatal(err)
			}
			root := filepath.Join(libRoot, filepath.FromSlash(tc.book))
			file := &models.MediaFile{
				ContentID: "book", ObservedRootPath: root, FilePath: filepath.Join(root, filepath.FromSlash(tc.file)),
				CodecAudio: probed.CodecAudio, AudioChannels: probed.AudioChannels, Bitrate: probed.Bitrate,
				AudioDetails: probed.AudioDetails, CreatedAt: added, UpdatedAt: added,
			}
			item := &models.MediaItem{ContentID: "book", Type: "audiobook", Title: "Nineteen Eighty-Four", AddedAt: &added, UpdatedAt: added}
			li := siloItemToLibraryItemDetail(item, []*models.MediaFile{file}, lib, "")
			b, err := json.Marshal(li.Media.AudioFiles[0])
			if err != nil {
				t.Fatal(err)
			}
			var got map[string]any
			if err := json.Unmarshal(b, &got); err != nil {
				t.Fatal(err)
			}
			for key, want := range tc.want {
				if !reflect.DeepEqual(got[key], want) {
					t.Errorf("%s = %#v, want %#v", key, got[key], want)
				}
			}
		})
	}
}
