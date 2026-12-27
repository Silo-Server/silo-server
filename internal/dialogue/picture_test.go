package dialogue

import (
	"context"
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
	failed := Row{State: StateFailed, Identity: IdentityOf(w.file), RetryAfter: &later}
	for _, tc := range []struct {
		name string
		row  *Row
		want []string
	}{
		{"not read yet", nil, []string{"en", "es"}},
		{"failed", &failed, []string{"es"}},
		{"failed, and due again", new(with(failed, func(r *Row) { r.RetryAfter = &earlier })), []string{"en", "es"}},
		{"failed before the file changed", new(with(failed, func(r *Row) { r.Identity.FileHash = "old" })), []string{"en", "es"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := pictureLister(w, tc.row).Languages(t.Context(), []*models.MediaFile{w.file})
			if err != nil || !slices.Equal(got[describeFileID], tc.want) {
				t.Fatalf("languages = %v (%v), want %v", got[describeFileID], err, tc.want)
			}
		})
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
