package dialogue

import (
	"cmp"
	"context"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"testing/fstest"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/subtitles"
)

// fakeReads answers SourceReads from maps, with no database.
type fakeReads struct {
	downloads map[int][]subtitles.DownloadedSubtitle
	timings   map[subtitles.ExternalTimingKey]*subtitles.ExternalTiming
}

func (f *fakeReads) ListDownloadedSubtitlesForFiles(_ context.Context, ids []int) (map[int][]subtitles.DownloadedSubtitle, error) {
	out := map[int][]subtitles.DownloadedSubtitle{}
	for _, id := range ids {
		if subs, ok := f.downloads[id]; ok {
			out[id] = subs
		}
	}
	return out, nil
}

func (f *fakeReads) ExternalTimingsByContent(_ context.Context, keys []subtitles.ExternalTimingKey) (map[subtitles.ExternalTimingKey]*subtitles.ExternalTiming, error) {
	out := map[subtitles.ExternalTimingKey]*subtitles.ExternalTiming{}
	for _, k := range keys {
		if row, ok := f.timings[k]; ok {
			out[k] = row
		}
	}
	return out, nil
}

const (
	describeLanguage = "en"
	describeFileID   = 7
	// sidecarHash stands for the hash a build read from the sidecar's bytes.
	sidecarHash = "hash-of-the-sidecar-bytes"
)

// world is one media file with its sources on disk and in the fake reads.
type world struct {
	t       *testing.T
	file    *models.MediaFile
	reads   *fakeReads
	sidecar string
}

func newWorld(t *testing.T) *world {
	t.Helper()
	path := filepath.Join(t.TempDir(), "Show.S01E01.en.srt")
	w := &world{t: t, sidecar: path, reads: &fakeReads{
		downloads: map[int][]subtitles.DownloadedSubtitle{},
		timings: map[subtitles.ExternalTimingKey]*subtitles.ExternalTiming{
			{MediaFileID: describeFileID, ContentSHA256: sidecarHash}: {
				ID: 11, MediaFileID: describeFileID, ContentSHA256: sidecarHash, Revision: 1,
			},
		},
	}}
	w.writeSidecar("1\n00:00:01,000 --> 00:00:02,000\nHello there\n", time.Unix(1_700_000_000, 0))
	modified := time.Unix(1_600_000_000, 0)
	w.file = &models.MediaFile{ID: describeFileID, FileHash: "abc", FileSize: 100, Duration: 1400, FileModifiedAt: &modified}
	return w
}

func (w *world) writeSidecar(content string, modified time.Time) {
	w.t.Helper()
	if err := os.WriteFile(w.sidecar, []byte(content), 0o600); err != nil {
		w.t.Fatal(err)
	}
	if err := os.Chtimes(w.sidecar, modified, modified); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) addSidecar() *world {
	w.file.ExternalSubtitles = append(w.file.ExternalSubtitles, models.ExternalSubtitle{Path: w.sidecar, Language: "eng", Format: "srt"})
	return w
}

func (w *world) addEmbedded(index int) *world {
	w.file.SubtitleTracks = append(w.file.SubtitleTracks, models.SubtitleTrack{
		Index: index, ContainerTrackID: strconv.Itoa(index + 1), Language: "eng", Codec: "subrip",
	})
	return w
}

func (w *world) addDownload(id int, revision int64) *world {
	w.reads.downloads[describeFileID] = []subtitles.DownloadedSubtitle{{
		ID: id, MediaFileID: describeFileID, Language: "en", Format: subtitles.FormatSRT, ContentSHA256: "download-hash", Revision: revision,
	}}
	return w
}

func (w *world) lister() *Lister { return &Lister{Reads: w.reads} }

// stored is the descriptor a build stores for the world's sources now, with
// failed sources skipped: the chosen sidecar gains the hash and correction of
// the bytes it read, as the builder records them.
func (w *world) stored(failed ...SourceRef) Source {
	w.t.Helper()
	lists, err := w.lister().Candidates(context.Background(), []*models.MediaFile{w.file}, describeLanguage, nil)
	if err != nil {
		w.t.Fatal(err)
	}
	src := Describe(refsOf(lists[describeFileID]), failed)
	if src.Chosen == nil {
		w.t.Fatal("the world has no source to choose")
	}
	if src.Chosen.Kind == KindSidecar {
		row := w.reads.timings[subtitles.ExternalTimingKey{MediaFileID: describeFileID, ContentSHA256: sidecarHash}]
		*src.Chosen = withContent(*src.Chosen, sidecarHash, row)
	}
	return src
}

// current is what a read finds for the world's sources now.
func (w *world) current(stored Source) Source {
	w.t.Helper()
	got, unanswered, err := w.lister().Current(context.Background(), []*models.MediaFile{w.file}, describeLanguage,
		map[int]Source{describeFileID: stored})
	if err != nil {
		w.t.Fatal(err)
	}
	if len(unanswered) > 0 {
		w.t.Fatalf("files %v unanswered, want every stat answered", unanswered)
	}
	return got[describeFileID]
}

// TestDescribeDetectsEachSourceChange pins Check 2: a transcript never answers
// after its source changed, and a fallback row stays current while the source
// that failed is unchanged.
func TestDescribeDetectsEachSourceChange(t *testing.T) {
	later := time.Unix(1_700_000_500, 0)
	cases := []struct {
		name string
		// setup builds the sources; failed lists the sources the stored
		// descriptor records as failed, if any; change then edits them.
		setup func(t *testing.T) *world
		// chosen is the kind of source the stored descriptor must choose,
		// from the ranking of sources rather than from Describe.
		chosen string
		failed func(w *world) []SourceRef
		change func(w *world)
		same   bool
	}{
		{name: "embedded track unchanged", same: true, setup: embeddedWorld, chosen: KindEmbedded},
		{
			name: "media modification time", setup: embeddedWorld, chosen: KindEmbedded,
			change: func(w *world) { moved := later; w.file.FileModifiedAt = &moved },
		},
		{name: "sidecar unchanged", same: true, setup: sidecarWorld, chosen: KindSidecar},
		{
			name: "sidecar size", setup: sidecarWorld, chosen: KindSidecar,
			change: func(w *world) {
				w.writeSidecar("1\n00:00:01,000 --> 00:00:02,000\nA longer line than before\n", time.Unix(1_700_000_000, 0))
			},
		},
		{
			// Rewritten in place with the same size: only the time moves.
			name: "sidecar modification time", setup: sidecarWorld, chosen: KindSidecar,
			change: func(w *world) {
				w.writeSidecar("1\n00:00:01,000 --> 00:00:02,000\nHello there\n", later)
			},
		},
		{
			name: "sidecar timing revision", setup: sidecarWorld, chosen: KindSidecar,
			change: func(w *world) {
				w.reads.timings[subtitles.ExternalTimingKey{MediaFileID: describeFileID, ContentSHA256: sidecarHash}].Revision = 2
			},
		},
		{name: "downloaded unchanged", same: true, setup: downloadedWorld, chosen: KindDownloaded},
		{
			name: "downloaded row replaced", setup: downloadedWorld, chosen: KindDownloaded,
			change: func(w *world) { w.addDownload(6, 1) },
		},
		{
			name: "downloaded revision", setup: downloadedWorld, chosen: KindDownloaded,
			change: func(w *world) { w.addDownload(5, 2) },
		},
		{
			name: "new embedded track ranks first", setup: sidecarWorld, chosen: KindSidecar,
			change: func(w *world) { w.addEmbedded(1) },
		},
		{
			// The embedded track failed and the sidecar answered; polls find
			// the row current while that track is as it was.
			name: "fallback with its failed track unchanged", same: true, setup: fallbackWorld, chosen: KindSidecar,
			failed: func(w *world) []SourceRef { return []SourceRef{embeddedRef(w)} },
		},
		{
			name: "fallback with the file of its failed track changed", setup: fallbackWorld, chosen: KindSidecar,
			failed: func(w *world) []SourceRef { return []SourceRef{embeddedRef(w)} },
			change: func(w *world) { moved := later; w.file.FileModifiedAt = &moved },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := tc.setup(t)
			var failed []SourceRef
			if tc.failed != nil {
				failed = tc.failed(w)
			}
			stored := w.stored(failed...)
			if stored.Chosen.Kind != tc.chosen {
				t.Fatalf("stored descriptor chooses a %s source, want %s: %+v", stored.Chosen.Kind, tc.chosen, stored)
			}
			if tc.change != nil {
				tc.change(w)
			}
			if got := w.current(stored).Equal(stored); got != tc.same {
				t.Fatalf("current descriptor equals the stored one = %v, want %v\nstored  %+v\ncurrent %+v",
					got, tc.same, stored, w.current(stored))
			}
		})
	}
}

func embeddedWorld(t *testing.T) *world { return newWorld(t).addEmbedded(0) }
func sidecarWorld(t *testing.T) *world  { return newWorld(t).addSidecar() }
func downloadedWorld(t *testing.T) *world {
	return newWorld(t).addDownload(5, 1)
}
func fallbackWorld(t *testing.T) *world { return newWorld(t).addEmbedded(0).addSidecar() }

// embeddedRef is the descriptor of the world's first embedded track.
func embeddedRef(w *world) SourceRef {
	lists, err := w.lister().Candidates(context.Background(), []*models.MediaFile{w.file}, describeLanguage, nil)
	if err != nil {
		w.t.Fatal(err)
	}
	if len(lists[describeFileID]) == 0 {
		w.t.Fatal("the world has no embedded candidate")
	}
	return lists[describeFileID][0].Ref
}

// with returns v after edit has changed a copy of it.
func with[T any](v T, edit func(*T)) T {
	edit(&v)
	return v
}

// sourceLabel names a candidate by what identifies it in the cases below.
func sourceLabel(c Candidate) string {
	switch c.Ref.Kind {
	case KindEmbedded:
		return "embedded:" + strconv.Itoa(c.Ref.StreamIndex) + "/" + c.Ref.ContainerTrackID
	case KindSidecar:
		return "sidecar:" + filepath.Base(c.Ref.Path)
	default:
		return "downloaded:" + strconv.Itoa(c.Ref.DownloadID)
	}
}

// candidateCase is one row of TestCandidatesFilterAndRank: the sources a file has, the language asked for and the candidates
// that come back.
type candidateCase struct {
	name      string
	language  string // the requested language; describeLanguage when empty
	tracks    []models.SubtitleTrack
	sidecars  []models.ExternalSubtitle // Path is a file name in the test's folder
	downloads []subtitles.DownloadedSubtitle
	want      []string
}

// candidateCases lists the cases of TestCandidatesFilterAndRank.
func candidateCases() []candidateCase {
	eng := func(index int) models.SubtitleTrack {
		return models.SubtitleTrack{Index: index, ContainerTrackID: strconv.Itoa(index + 1), Language: "eng", Codec: "subrip"}
	}
	side := func(name string) models.ExternalSubtitle {
		return models.ExternalSubtitle{Path: name, Language: "eng", Format: "srt"}
	}
	dl := func(id int) subtitles.DownloadedSubtitle {
		return subtitles.DownloadedSubtitle{ID: id, MediaFileID: describeFileID, Language: "en", Format: subtitles.FormatSRT, ContentSHA256: "download-hash", Revision: 1}
	}
	return []candidateCase{
		{
			name:      "untagged and other-language sources are not candidates",
			tracks:    []models.SubtitleTrack{eng(0), with(eng(1), func(t *models.SubtitleTrack) { t.Language = "" }), with(eng(2), func(t *models.SubtitleTrack) { t.Language = "fra" })},
			sidecars:  []models.ExternalSubtitle{side("a.srt"), with(side("b.srt"), func(s *models.ExternalSubtitle) { s.Language = "" }), with(side("c.srt"), func(s *models.ExternalSubtitle) { s.Language = "fra" })},
			downloads: []subtitles.DownloadedSubtitle{dl(1), with(dl(2), func(d *subtitles.DownloadedSubtitle) { d.Language = "" }), with(dl(3), func(d *subtitles.DownloadedSubtitle) { d.Language = "fr" })},
			want:      []string{"embedded:0/1", "sidecar:a.srt", "downloaded:1"},
		},
		{
			name:     "a requested language matches through its canonical code",
			language: "eng",
			tracks:   []models.SubtitleTrack{with(eng(0), func(t *models.SubtitleTrack) { t.Language = "en" })},
			want:     []string{"embedded:0/1"},
		},
		{
			name:      "a regional tag is the same language as the one asked",
			tracks:    []models.SubtitleTrack{with(eng(0), func(t *models.SubtitleTrack) { t.Language = "en-US" }), with(eng(1), func(t *models.SubtitleTrack) { t.Language = "fr-CA" })},
			sidecars:  []models.ExternalSubtitle{with(side("a.srt"), func(s *models.ExternalSubtitle) { s.Language = "en-GB" })},
			downloads: []subtitles.DownloadedSubtitle{with(dl(1), func(d *subtitles.DownloadedSubtitle) { d.Language = "en-AU" })},
			want:      []string{"embedded:0/1", "sidecar:a.srt", "downloaded:1"},
		},
		{
			name:     "a read in a regional tag finds the plain language and its other regions",
			language: "en-US",
			tracks:   []models.SubtitleTrack{with(eng(0), func(t *models.SubtitleTrack) { t.Language = "en" }), with(eng(1), func(t *models.SubtitleTrack) { t.Language = "en-GB" })},
			want:     []string{"embedded:0/1", "embedded:1/2"},
		},
		{
			name:     "a script tag stays apart from the other script",
			language: "zh-Hant",
			tracks: []models.SubtitleTrack{
				with(eng(0), func(t *models.SubtitleTrack) { t.Language = "zh-Hant" }), with(eng(1), func(t *models.SubtitleTrack) { t.Language = "zh-Hans" }),
				with(eng(2), func(t *models.SubtitleTrack) { t.Language = "zh-TW" }), with(eng(3), func(t *models.SubtitleTrack) { t.Language = "zh-CN" }),
			},
			want: []string{"embedded:0/1", "embedded:2/3"},
		},
		{
			name:     "forced sources are not candidates",
			tracks:   []models.SubtitleTrack{eng(0), with(eng(1), func(t *models.SubtitleTrack) { t.Forced = true })},
			sidecars: []models.ExternalSubtitle{side("a.srt"), with(side("b.srt"), func(s *models.ExternalSubtitle) { s.Forced = true })},
			want:     []string{"embedded:0/1", "sidecar:a.srt"},
		},
		{
			name:     "commentary sources are not candidates",
			tracks:   []models.SubtitleTrack{eng(0), with(eng(1), func(t *models.SubtitleTrack) { t.Title = "Director Commentary" })},
			sidecars: []models.ExternalSubtitle{side("a.srt"), with(side("b.srt"), func(s *models.ExternalSubtitle) { s.Title = "Commentary" })},
			want:     []string{"embedded:0/1", "sidecar:a.srt"},
		},
		{
			name:      "image codecs and non-text formats are not candidates",
			tracks:    []models.SubtitleTrack{eng(0), with(eng(1), func(t *models.SubtitleTrack) { t.Codec = "hdmv_pgs_subtitle" })},
			sidecars:  []models.ExternalSubtitle{side("a.srt"), with(side("b.sub"), func(s *models.ExternalSubtitle) { s.Format = "sub" })},
			downloads: []subtitles.DownloadedSubtitle{dl(1), with(dl(2), func(d *subtitles.DownloadedSubtitle) { d.Format = subtitles.FormatSUB })},
			want:      []string{"embedded:0/1", "sidecar:a.srt", "downloaded:1"},
		},
		{
			name:      "regular before hearing-impaired and embedded before sidecar before downloaded",
			tracks:    []models.SubtitleTrack{with(eng(0), func(t *models.SubtitleTrack) { t.HearingImpaired = true }), eng(1)},
			sidecars:  []models.ExternalSubtitle{with(side("a.srt"), func(s *models.ExternalSubtitle) { s.HearingImpaired = true }), side("b.srt")},
			downloads: []subtitles.DownloadedSubtitle{with(dl(1), func(d *subtitles.DownloadedSubtitle) { d.HearingImpaired = true }), dl(2)},
			want:      []string{"embedded:1/2", "embedded:0/1", "sidecar:b.srt", "sidecar:a.srt", "downloaded:2", "downloaded:1"},
		},
		{
			name:      "the lowest stream index and download row ID come first",
			tracks:    []models.SubtitleTrack{eng(2), eng(0), eng(1)},
			downloads: []subtitles.DownloadedSubtitle{dl(9), dl(4)},
			want:      []string{"embedded:0/1", "embedded:1/2", "embedded:2/3", "downloaded:4", "downloaded:9"},
		},
		{
			name: "AI-made downloads rank after provider downloads",
			downloads: []subtitles.DownloadedSubtitle{
				with(dl(1), func(d *subtitles.DownloadedSubtitle) { d.Provider = subtitles.ProviderTranscribed }),
				with(dl(2), func(d *subtitles.DownloadedSubtitle) { d.Provider = subtitles.ProviderTranslated }),
				with(dl(3), func(d *subtitles.DownloadedSubtitle) { d.Provider = "opensubtitles"; d.HearingImpaired = true }),
				with(dl(4), func(d *subtitles.DownloadedSubtitle) { d.Provider = "opensubtitles" }),
			},
			want: []string{"downloaded:4", "downloaded:3", "downloaded:1", "downloaded:2"},
		},
	}
}

// TestCandidatesFilterAndRank pins the source list: which sources are
// candidates, and in what order. A label is kind, then the stream index
// and container track ID, the sidecar's file name, or the download's row ID.
func TestCandidatesFilterAndRank(t *testing.T) {
	cases := candidateCases()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			w.file.SubtitleTracks = tc.tracks
			for _, s := range tc.sidecars {
				s.Path = filepath.Join(filepath.Dir(w.sidecar), s.Path)
				if err := os.WriteFile(s.Path, []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
				w.file.ExternalSubtitles = append(w.file.ExternalSubtitles, s)
			}
			w.reads.downloads[describeFileID] = tc.downloads
			lists, err := w.lister().Candidates(t.Context(), []*models.MediaFile{w.file}, cmp.Or(tc.language, describeLanguage), nil)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, c := range lists[describeFileID] {
				got = append(got, sourceLabel(c))
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("candidates = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestCurrentAnswersHealthyFilesWhileOneFilesStatDoesNotReturn pins that a
// mount that stops answering costs the call only its own files. The wedged
// file comes first; its stat blocks until its context ends, as a stat on a
// hung mount does. The call still returns, reports that file unanswered, and
// describes the file on the healthy mount.
func TestCurrentAnswersHealthyFilesWhileOneFilesStatDoesNotReturn(t *testing.T) {
	healthy := newWorld(t).addSidecar()
	wedged := newWorld(t).addSidecar()
	wedged.file.ID = healthy.file.ID + 1

	// A stat that honors its context as fspath.StatContext does: it answers
	// at once while the context lives, and fails once it has ended. A call
	// that lists the files one after another reaches the healthy file only
	// after the deadline has ended the context, and reports it unanswered.
	stat := func(ctx context.Context, path string) (os.FileInfo, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if path != wedged.sidecar {
			return os.Stat(path)
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	lister := &Lister{Reads: healthy.reads, Stat: stat, deadline: 200 * time.Millisecond}

	type outcome struct {
		current    map[int]Source
		unanswered map[int]bool
		err        error
	}
	done := make(chan outcome, 1)
	go func() {
		current, unanswered, err := lister.Current(t.Context(), []*models.MediaFile{wedged.file, healthy.file}, describeLanguage, nil)
		done <- outcome{current, unanswered, err}
	}()
	select {
	case got := <-done:
		if got.err != nil {
			t.Fatal(got.err)
		}
		if !got.unanswered[wedged.file.ID] || got.unanswered[healthy.file.ID] {
			t.Fatalf("unanswered = %v, want only the wedged file %d", got.unanswered, wedged.file.ID)
		}
		if got.current[healthy.file.ID].Chosen == nil {
			t.Fatalf("current = %+v, want the healthy file %d described", got.current, healthy.file.ID)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Current did not return while one file's stat was wedged")
	}
}

// TestCurrentByLanguageWaitsOneDeadline pins that one call over files in two
// languages waits once: an English file and a Spanish file whose stats stall,
// and an English file whose stat answers at once, in one call with a 5-second
// deadline, return after exactly 5 seconds with the stalled files unanswered
// and the third answered. A call per language would wait 5 seconds for each
// stalled file, 10 in all. The clock is virtual, so the wait costs no time.
func TestCurrentByLanguageWaitsOneDeadline(t *testing.T) {
	const deadline = 5 * time.Second
	sidecar := func(id int, path, language string) *models.MediaFile {
		return &models.MediaFile{ID: id, ExternalSubtitles: []models.ExternalSubtitle{{Path: path, Language: language, Format: "srt"}}}
	}
	files := []*models.MediaFile{
		sidecar(1, "english.srt", "eng"),
		sidecar(2, "spanish.srt", "spa"),
		sidecar(3, "fast.srt", "eng"),
	}
	languages := map[int]string{1: "en", 2: "es", 3: "en"}
	// Only fast.srt exists; every other stat blocks until its context ends, as
	// fspath.StatContext does on a stalled mount.
	mount := fstest.MapFS{"fast.srt": {Data: []byte("x"), ModTime: time.Unix(1_700_000_000, 0)}}
	stat := func(ctx context.Context, path string) (os.FileInfo, error) {
		if path != "fast.srt" {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return fs.Stat(mount, path)
	}

	var (
		elapsed    time.Duration
		current    map[int]Source
		unanswered map[int]bool
		err        error
	)
	synctest.Test(t, func(t *testing.T) {
		lister := &Lister{Reads: &fakeReads{}, Stat: stat}
		start := time.Now()
		current, unanswered, err = lister.CurrentByLanguage(t.Context(), files, languages, nil, deadline)
		elapsed = time.Since(start)
	})
	if elapsed != deadline {
		t.Fatalf("CurrentByLanguage returned after %v, want %v", elapsed, deadline)
	}
	if err != nil {
		t.Fatalf("CurrentByLanguage: %v", err)
	}
	if want := map[int]bool{1: true, 2: true}; !maps.Equal(unanswered, want) {
		t.Fatalf("unanswered = %v, want %v", unanswered, want)
	}
	fast := current[3]
	if len(current) != 1 || fast.Chosen == nil || fast.Chosen.Kind != KindSidecar || fast.Chosen.Path != "fast.srt" {
		t.Fatalf("current = %+v, want only file 3, from its sidecar fast.srt", current)
	}
}
