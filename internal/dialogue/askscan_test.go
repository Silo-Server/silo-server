package dialogue

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

// termStore serves stored transcripts from memory in the order asked, as
// Store.Payloads does.
type termStore map[int]termRow

type termRow struct {
	ident   Identity
	src     Source
	payload []byte
}

func (s termStore) Payloads(ctx context.Context, ids []int, _ string,
	each func(int, Identity, Source, []byte) error,
) error {
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		row, ok := s[id]
		if !ok {
			continue
		}
		if err := each(id, row.ident, row.src, row.payload); err != nil {
			if errors.Is(err, errStop) {
				return nil
			}
			return err
		}
	}
	return nil
}

// add stores a transcript of lines, one every five seconds, and returns its file.
func (s termStore) add(t *testing.T, id int, lines ...string) *models.MediaFile {
	t.Helper()
	cues := make([]Cue, len(lines))
	for i, line := range lines {
		start := time.Duration(i) * 5 * time.Second
		cues[i] = Cue{Start: start, End: start + time.Second, Text: line}
	}
	payload, err := Encode(Transcript{Cues: cues})
	if err != nil {
		t.Fatal(err)
	}
	file := &models.MediaFile{ID: id, FileHash: "hash", FileSize: int64(id), Duration: 60}
	s[id] = termRow{ident: IdentityOf(file), src: Source{Chosen: &SourceRef{Kind: "embedded", StreamIndex: id}}, payload: payload}
	return file
}

func TestScanTerms(t *testing.T) {
	parsed := 0
	parseTermFrame = func(raw []byte) (frame, error) {
		parsed++
		return parseFrame(raw)
	}
	t.Cleanup(func() { parseTermFrame = parseFrame })
	roomy := ReadBudget{Deadline: time.Now().Add(time.Hour), Bytes: 1 << 20}
	// marksOf is the terms of each matching file's cues, by file ID.
	marksOf := func(scan TermScan) map[int][]uint8 {
		out := map[int][]uint8{}
		for _, f := range scan.Files {
			out[f.FileID] = f.Terms
		}
		return out
	}

	t.Run("words", func(t *testing.T) {
		store := termStore{}
		inside := store.add(t, 1, "The beta version")
		edge := store.add(t, 2, "Nothing here", "Eta, get out!")
		stale := store.add(t, 3, "Eta again")
		stale.FileSize++
		parsed = 0

		scan, err := ScanTerms(t.Context(), store, []*models.MediaFile{inside, edge, stale}, "en",
			[]string{"eta", "get out"}, roomy)
		if err != nil {
			t.Fatal(err)
		}
		got := marksOf(scan)
		if _, ok := got[inside.ID]; ok {
			t.Error("a term inside a word matched")
		}
		if !slices.Equal(got[edge.ID], []uint8{0, 0b11}) {
			t.Error("the terms at word edges are not marked on their cue")
		}
		if _, ok := got[stale.ID]; ok {
			t.Error("a transcript of another state of the file was read")
		}
		if parsed != 1 {
			t.Error("a file with no term was parsed")
		}
		if len(scan.Files) == 1 && (!scan.Files[0].Source.Equal(store[edge.ID].src) || len(scan.Files[0].Cues) != 2) {
			t.Error("a match lost its stored source or its cues")
		}
		if len(scan.Unreached) != 0 {
			t.Error("a scan inside its budget reports a cut")
		}
	})

	t.Run("han", func(t *testing.T) {
		store := termStore{}
		file := store.add(t, 1, "私は東京へ行く")
		scan, err := ScanTerms(t.Context(), store, []*models.MediaFile{file}, "ja", []string{"東京"}, roomy)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(marksOf(scan)[file.ID], []uint8{1}) {
			t.Error("a Han term did not match inside a run")
		}
	})

	t.Run("budget", func(t *testing.T) {
		store := termStore{}
		var files []*models.MediaFile
		var ids []int
		for id := 1; id <= payloadBatch+2; id++ {
			files = append(files, store.add(t, id, "eta"))
			ids = append(ids, id)
		}
		scan, err := ScanTerms(t.Context(), store, files, "en", []string{"eta"},
			ReadBudget{Deadline: roomy.Deadline, Bytes: 4})
		if err != nil {
			t.Fatal(err)
		}
		if len(scan.Files) != payloadBatch || !slices.Equal(scan.Unreached, ids[payloadBatch:]) {
			t.Error("a few-byte budget did not cut after the first batch")
		}

		scan, err = ScanTerms(t.Context(), store, files, "en", []string{"eta"},
			ReadBudget{Deadline: time.Now().Add(-time.Second), Bytes: roomy.Bytes})
		if err != nil || len(scan.Files) != 0 || !slices.Equal(scan.Unreached, ids) {
			t.Error("a spent time budget did not cut the whole scan")
		}
	})
}
