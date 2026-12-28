package dialogue

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/embeddedsub"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/subtitles"
)

// readsEnglish reads English pictures only.
type readsEnglish struct{}

func (readsEnglish) Reads(language string) bool { return language == pictureLanguage }

// rowOf is a transcript store holding at most one row, for every file.
type rowOf struct {
	ReadStore
	row *Row
}

func (r rowOf) Status(_ context.Context, ids []int, _ string) (map[int]Row, time.Time, error) {
	rows := map[int]Row{}
	for _, id := range ids {
		if r.row != nil {
			rows[id] = *r.row
		}
	}
	return rows, time.Now(), nil
}

func pgs(index int, language string) models.SubtitleTrack {
	return models.SubtitleTrack{Index: index, ContainerTrackID: string(rune('1' + index)), Language: language, Codec: "hdmv_pgs_subtitle"}
}

func pictureLister(w *world, row *Row) *Lister {
	return &Lister{Reads: w.reads, Pictures: readsEnglish{}, Rows: rowOf{row: row}}
}

// TestPictureTracksRankAfterText: English pictures are the last source tried,
// a regular track before a hearing-impaired one; forced and commentary tracks
// and pictures in another language never are, nor any when the server has no
// reader or the container has no index to find them by.
func TestPictureTracksRankAfterText(t *testing.T) {
	w := newWorld(t).addDownload(1, 1)
	w.file.Container = "mkv"
	w.file.SubtitleTracks = []models.SubtitleTrack{
		with(pgs(0, "eng"), func(t *models.SubtitleTrack) { t.HearingImpaired = true }),
		pgs(1, "en-US"),
		with(pgs(2, "eng"), func(t *models.SubtitleTrack) { t.Forced = true }),
		with(pgs(3, "eng"), func(t *models.SubtitleTrack) { t.Title = "Commentary" }),
		pgs(4, "fra"),
	}
	list := func(l *Lister, language string) []string {
		t.Helper()
		lists, err := l.Candidates(t.Context(), []*models.MediaFile{w.file}, language, nil)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, c := range lists[describeFileID] {
			got = append(got, c.Ref.Kind+":"+c.Ref.ContainerTrackID)
		}
		return got
	}
	if got, want := list(pictureLister(w, nil), "en"), []string{"downloaded:", "picture:2", "picture:1"}; !slices.Equal(got, want) {
		t.Fatalf("candidates = %v, want %v", got, want)
	}
	// The build is queued by the source it reads first: the download here, and
	// the pictures once it is gone, at a retry too.
	queued := func(w *world, row *Row) bool {
		t.Helper()
		queue := &fileQueue{}
		if _, err := NewService(rowOf{row: row}, pictureLister(w, row), queue).Transcript(t.Context(), w.file, "en"); err != nil || len(queue.files) != 1 {
			t.Fatalf("queued %v (%v), want one build", queue.files, err)
		}
		return queue.pictures
	}
	bare := newWorld(t)
	bare.file.Container, bare.file.SubtitleTracks = "mkv", w.file.SubtitleTracks
	due := time.Now().Add(-time.Hour)
	failed := func(w *world) *Row {
		lists, err := pictureLister(w, nil).Candidates(t.Context(), []*models.MediaFile{w.file}, "en", nil)
		if err != nil {
			t.Fatal(err)
		}
		return &Row{State: StateFailed, Version: PayloadVersion, Identity: IdentityOf(w.file), Source: Source{Skipped: refsOf(lists[describeFileID])}, RetryAfter: &due}
	}
	if queued(w, nil) || queued(w, failed(w)) {
		t.Error("a file with a download is queued as pictures")
	}
	if !queued(bare, nil) || !queued(bare, failed(bare)) {
		t.Error("a file with pictures alone, or its retry, is queued as text")
	}
	if got := list(pictureLister(w, nil), "fr"); got != nil {
		t.Fatalf("French candidates = %v, want none", got)
	}
	if got := list(w.lister(), "en"); len(got) != 1 {
		t.Fatalf("candidates without a reader = %v, want the download alone", got)
	}
	w.file.Container = "m2ts"
	if got := list(pictureLister(w, nil), "en"); len(got) != 1 {
		t.Fatalf("candidates of an M2TS file = %v, want the download alone", got)
	}
}

// TestLanguagesOfferPicturesUntilTheyFail: a file with English pictures offers
// English beside its text languages. While a failed read waits out its
// backoff the file offers only its text, so a recap is written from that; a
// failure of an earlier version of the file doesn't count.
func TestLanguagesOfferPicturesUntilTheyFail(t *testing.T) {
	w := newWorld(t)
	w.file.Container = "mkv"
	w.file.SubtitleTracks = []models.SubtitleTrack{pgs(0, "eng"), {Index: 1, ContainerTrackID: "2", Language: "spa", Codec: "subrip"}}
	later, earlier := time.Now().Add(time.Hour), time.Now().Add(-time.Hour)
	read := pictureTracks(w.file, "en")[0].Ref
	failed := Row{State: StateFailed, Version: PayloadVersion, Identity: IdentityOf(w.file), Source: Source{Skipped: []SourceRef{read}}, RetryAfter: &later}
	for _, tc := range []struct {
		name string
		row  *Row
		want []string
	}{
		{"not read yet", nil, []string{"en", "es"}},
		{"failed", &failed, []string{"es"}},
		{"failed, and due again", new(with(failed, func(r *Row) { r.RetryAfter = &earlier })), []string{"en", "es"}},
		{"failed before the file changed", new(with(failed, func(r *Row) { r.Identity.FileHash = "old" })), []string{"en", "es"}},
		{"failed on a track since replaced", new(with(failed, func(r *Row) {
			r.Source.Skipped = []SourceRef{with(read, func(ref *SourceRef) { ref.FileModifiedAt-- })}
		})), []string{"en", "es"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := pictureLister(w, tc.row).Languages(t.Context(), []*models.MediaFile{w.file})
			if err != nil || !slices.Equal(got[describeFileID], tc.want) {
				t.Fatalf("languages = %v (%v), want %v", got[describeFileID], err, tc.want)
			}
		})
	}
}

// TestAServerWithoutAReaderUsesPicturesAnotherRead: on a cluster where one
// server lacks Tesseract, that server shows the transcript another one read
// from pictures and never takes the row from it. It offers no pictures nobody
// has read, and builds none.
func TestAServerWithoutAReaderUsesPicturesAnotherRead(t *testing.T) {
	w := newWorld(t)
	w.file.Container = "mkv"
	w.file.SubtitleTracks = []models.SubtitleTrack{pgs(0, "eng")}
	files := []*models.MediaFile{w.file}
	read := pictureTracks(w.file, "en")[0].Ref
	stored := Row{State: StateComplete, Version: PayloadVersion, Identity: IdentityOf(w.file), Source: Source{Chosen: &read}}
	bare := func(row *Row) *Lister { return &Lister{Reads: w.reads, Rows: rowOf{row: row}} }

	current, _, err := bare(&stored).Current(t.Context(), files, "en", map[int]Source{describeFileID: stored.Source})
	if err != nil || !current[describeFileID].Equal(stored.Source) {
		t.Errorf("current source = %+v (%v), want the stored one", current[describeFileID], err)
	}
	if got, err := bare(&stored).Languages(t.Context(), files); err != nil || !slices.Equal(got[describeFileID], []string{"en"}) {
		t.Errorf("languages of a read file = %v (%v), want en", got, err)
	}
	if got, err := bare(nil).Languages(t.Context(), files); err != nil || len(got) != 0 {
		t.Errorf("languages of an unread file = %v (%v), want none", got, err)
	}

	// Text that failed before the pictures were read leaves the row to the
	// server that read them too.
	w.addEmbedded(1)
	text := trackCandidates(w.file, "en", KindEmbedded, usableTrack)[0].Ref
	afterText := with(stored, func(r *Row) { r.Source.Skipped = []SourceRef{text} })
	store := &recordingStore{row: &afterText}
	if err := NewBuilder(BuilderConfig{Node: "n1", Store: store, Lister: bare(&afterText)}).Ensure(t.Context(), w.file, "en"); !errors.Is(err, ErrNoSource) || len(store.claims) != 0 {
		t.Errorf("Ensure = %v with %d claims, want ErrNoSource and none", err, len(store.claims))
	}

	// Text added since outranks the pictures, and any server can read it.
	w.addSidecar()
	store = &recordingStore{row: &afterText}
	if err := NewBuilder(BuilderConfig{Node: "n1", Store: store, Lister: bare(&afterText)}).Ensure(t.Context(), w.file, "en"); err != nil || len(store.completes) != 1 || store.completes[0].src.Chosen.Kind != KindSidecar {
		t.Errorf("Ensure with a new sidecar = %v and completed %+v, want the sidecar", err, store.completes)
	}
	w.writeSidecar("no cues", time.Unix(1_700_000_100, 0))
	store = &recordingStore{row: &afterText}
	if err := NewBuilder(BuilderConfig{Node: "n1", Store: store, Lister: bare(&afterText)}).Ensure(t.Context(), w.file, "en"); err != nil || len(store.failures) != 1 || slices.Contains(store.failures[0].src.Skipped, read) {
		t.Errorf("Ensure with an unreadable sidecar = %v and failed %+v, want a failure that leaves the pictures out", err, store.failures)
	}
}

// TestFailedPicturesAreNoSubtitles: while English pictures wait out a failed
// read, a reader that asks for English is told there is none and goes on to
// the file's text; a failed text source still reads failed.
func TestFailedPicturesAreNoSubtitles(t *testing.T) {
	w := newWorld(t)
	w.file.Container = "mkv"
	w.file.SubtitleTracks = []models.SubtitleTrack{pgs(0, "eng")}
	later := time.Now().Add(time.Hour)
	status := func(file *models.MediaFile, tracks []Candidate) FileStatus {
		t.Helper()
		row := &Row{State: StateFailed, Version: PayloadVersion, Identity: IdentityOf(file), Source: Source{Skipped: refsOf(tracks)}, RetryAfter: &later}
		got, err := NewService(rowOf{row: row}, pictureLister(w, row), nil).Transcript(t.Context(), file, "en")
		if err != nil {
			t.Fatal(err)
		}
		return got.Status
	}
	if got := status(w.file, pictureTracks(w.file, "en")); got != FileNoSubtitles {
		t.Errorf("failed pictures read %s, want %s", got, FileNoSubtitles)
	}
	text := newWorld(t).addEmbedded(0).file
	if got := status(text, trackCandidates(text, "en", KindEmbedded, usableTrack)); got != FileFailed {
		t.Errorf("a failed text track reads %s, want %s", got, FileFailed)
	}
}

// fakePictures reads each track as the cues counted under its container ID,
// one a second from the source's start time of 10 seconds.
type fakePictures map[string]int

func (f fakePictures) ReadPictures(_ context.Context, _ string, ref playback.EmbeddedSubtitleRef) (*playback.SubtitlePacketInput, error) {
	return &playback.SubtitlePacketInput{Packets: make([]embeddedsub.Packet, f[ref.ContainerTrackID]), SourceStartTime: 10 * time.Second}, nil
}

func (f fakePictures) ReadCues(_ context.Context, packets []embeddedsub.Packet, _ string) ([]subtitles.SubtitleCue, error) {
	cues := make([]subtitles.SubtitleCue, len(packets))
	for i := range cues {
		start := time.Duration(10+i) * time.Second
		cues[i] = subtitles.SubtitleCue{Start: start, End: start + time.Second, Lines: []string{"Line."}}
	}
	return cues, nil
}

// payloadStore keeps the transcript a build stores.
type payloadStore struct {
	recordingStore
	payload []byte
}

func (s *payloadStore) Complete(ctx context.Context, key Key, node string, ident Identity, src Source, payload []byte, cues int) (bool, error) {
	s.payload = payload
	return s.recordingStore.Complete(ctx, key, node, ident, src, payload, cues)
}

// TestEnsureReadsPictures: a track of signs alone is passed over for the one
// that holds the dialogue, whose times are moved to the timeline players use.
func TestEnsureReadsPictures(t *testing.T) {
	w := newWorld(t)
	w.file.Container = "mkv"
	w.file.SubtitleTracks = []models.SubtitleTrack{pgs(0, "eng"), pgs(1, "eng")}
	store := &payloadStore{}
	tracks := fakePictures{"1": 20, "2": 400}
	b := NewBuilder(BuilderConfig{Node: "n1", Store: store, Lister: pictureLister(w, nil), Pictures: tracks, PictureText: tracks})
	if err := b.Ensure(t.Context(), w.file, "en"); err != nil {
		t.Fatal(err)
	}
	if len(store.completes) != 1 {
		t.Fatalf("completed %d times (failures %+v), want once", len(store.completes), store.failures)
	}
	src := store.completes[0].src
	if src.Chosen.Kind != KindPicture || src.Chosen.ContainerTrackID != "2" || len(src.Skipped) != 1 {
		t.Fatalf("source = %+v, want track 2 with track 1 skipped", src)
	}
	transcript, err := Decode(store.payload)
	if err != nil || len(transcript.Cues) != 400 || transcript.Cues[0].Start != 0 {
		t.Fatalf("transcript = %d cues (%v), want 400 from 0 s", len(transcript.Cues), err)
	}
}
