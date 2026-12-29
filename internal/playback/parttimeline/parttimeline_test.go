package parttimeline

import (
	"errors"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

func part(id, index, duration, folder int) *models.MediaFile {
	return &models.MediaFile{ID: id, ContentID: "movie", MediaFolderID: folder, Duration: duration, PresentationKind: "multipart_movie",
		PresentationGroupKey: "movie", PresentationPartIndex: index, PresentationPartTotal: 2}
}

func everyone(*models.MediaFile) bool { return true }

func TestSavePlacesAPart(t *testing.T) {
	one, two, short := part(1, 1, 120, 7), part(2, 2, 100, 7), part(3, 2, 60, 7)
	elsewhere := part(4, 2, 110, 8)
	gone := part(5, 2, 130, 7)
	gone.MissingSince = new(time.Now())
	files := []*models.MediaFile{one, two, short, elsewhere, gone}
	timeline, err := New(files, one)
	if err != nil || timeline.Total() != 220 {
		t.Fatalf("total %v, %v, want 220", timeline.Total(), err)
	}
	for _, tc := range []struct {
		name            string
		playing         *models.MediaFile
		local           float64
		position, total float64
		err             error
	}{
		{name: "second part", playing: two, local: 35, position: 155, total: 220},
		{name: "a shorter copy ends its part", playing: short, local: 61, position: 220, total: 220},
		// Reported on the longer copy, retried after a quality change.
		{name: "a sample from a longer copy", playing: short, local: 65, position: 185, total: 220},
		{name: "past every copy", playing: short, local: 160, err: ErrUnplaced},
		{name: "a longer copy in another library", playing: elsewhere, local: 105, position: 225, total: 230},
		{name: "a missing copy longer than the rest", playing: gone, local: 35, err: ErrIncomplete},
	} {
		t.Run(tc.name, func(t *testing.T) {
			saved, err := timeline.Save(tc.playing, tc.local)
			if !errors.Is(err, tc.err) || saved.Position != tc.position || saved.Duration != tc.total {
				t.Fatalf("saved %+v, %v, want %v of %v, %v", saved, err, tc.position, tc.total, tc.err)
			}
		})
	}
}

func TestSavedPoint(t *testing.T) {
	one, two := part(1, 1, 120, 7), part(2, 2, 120, 7)
	single := &models.MediaFile{ID: 9, ContentID: "movie", MediaFolderID: 7, Duration: 240}
	files := []*models.MediaFile{one, two, single}
	// The longer copy of part one is gone since the position was saved.
	rescanned := []*models.MediaFile{part(1, 1, 100, 7), two}
	missing := part(1, 1, 120, 7)
	missing.MissingSince = new(time.Now())
	for _, tc := range []struct {
		name  string
		files []*models.MediaFile
		row   userstore.WatchProgress
		want  Point
		err   error
	}{
		{name: "file and position", files: files, row: userstore.WatchProgress{PositionSeconds: 155, DurationSeconds: 240, LastFileID: new(2), FilePositionSeconds: new(35.0)}, want: Point{2, 35}},
		{name: "an earlier part changed length", files: rescanned, row: userstore.WatchProgress{PositionSeconds: 155, DurationSeconds: 240, LastFileID: new(2), FilePositionSeconds: new(35.0)}, want: Point{2, 35}},
		{name: "another part is missing", files: []*models.MediaFile{missing, two}, row: userstore.WatchProgress{PositionSeconds: 155, DurationSeconds: 240, LastFileID: new(2), FilePositionSeconds: new(35.0)}, want: Point{2, 35}},
		{name: "stopped as the first part ended", files: files, row: userstore.WatchProgress{PositionSeconds: 120, DurationSeconds: 240, LastFileID: new(1), FilePositionSeconds: new(120.0)}, want: Point{2, 0}},
		{name: "another library's copy is longer", files: append([]*models.MediaFile{part(4, 1, 130, 8)}, files...), row: userstore.WatchProgress{PositionSeconds: 120, DurationSeconds: 240, LastFileID: new(1), FilePositionSeconds: new(120.0)}, want: Point{2, 0}},
		{name: "the file is gone", files: files, row: userstore.WatchProgress{PositionSeconds: 155, DurationSeconds: 240, LastFileID: new(77), FilePositionSeconds: new(35.0)}, want: Point{2, 35}},
		{name: "the file is gone and so is a part", files: []*models.MediaFile{missing, two}, row: userstore.WatchProgress{PositionSeconds: 155, DurationSeconds: 240, LastFileID: new(77), FilePositionSeconds: new(35.0)}, err: ErrIncomplete},
		{name: "saved on a single file", files: files, row: userstore.WatchProgress{PositionSeconds: 155, DurationSeconds: 240, LastFileID: new(9)}, want: Point{2, 35}},
		{name: "imported for the whole item", files: files, row: userstore.WatchProgress{PositionSeconds: 155, DurationSeconds: 240}, want: Point{2, 35}},
		{name: "imported from a server whose copy runs longer", files: files, row: userstore.WatchProgress{PositionSeconds: 60, DurationSeconds: 250, LastFileID: new(2)}, want: Point{1, 60}},
		{name: "Jellyfin play from before the field", files: files, row: userstore.WatchProgress{PositionSeconds: 35, DurationSeconds: 120, LastFileID: new(2)}, want: Point{2, 35}},
		{name: "Jellyfin play that never stopped", files: files, row: userstore.WatchProgress{PositionSeconds: 35, DurationSeconds: 120}, want: Point{1, 35}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := SavedPoint(tc.files, one, tc.row)
			if !errors.Is(err, tc.err) || got != tc.want {
				t.Fatalf("resolved %+v, %v, want %+v, %v", got, err, tc.want, tc.err)
			}
		})
	}
}

func TestStartPointFromAnOlderClient(t *testing.T) {
	one, two := part(1, 1, 60, 7), part(2, 2, 120, 7)
	files := []*models.MediaFile{one, two}
	row := &userstore.WatchProgress{PositionSeconds: 95, DurationSeconds: 180, LastFileID: new(2), FilePositionSeconds: new(35.0)}
	inFile := &userstore.WatchProgress{PositionSeconds: 35, DurationSeconds: 120, LastFileID: new(2)}
	for _, tc := range []struct {
		name      string
		requested *models.MediaFile
		row       *userstore.WatchProgress
		position  float64
		want      Point
		ok        bool
	}{
		{name: "saved position", requested: two, row: row, position: 95, want: Point{2, 35}, ok: true},
		{name: "saved position with a rewind", requested: two, row: row, position: 88, want: Point{2, 28}, ok: true},
		{name: "saved position on the first part", requested: one, row: row, position: 95, want: Point{2, 35}, ok: true},
		{name: "past the file with nothing saved", requested: one, position: 95, want: Point{2, 35}, ok: true},
		{name: "start over", requested: one, row: row, position: 0},
		{name: "a seek inside the file", requested: two, row: row, position: 20},
		{name: "a position saved inside the file", requested: two, row: inFile, position: 35},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok, err := StartPoint(files, tc.requested, tc.row, tc.position)
			if err != nil || ok != tc.ok || got != tc.want {
				t.Fatalf("resolved %+v %t, %v, want %+v %t", got, ok, err, tc.want, tc.ok)
			}
		})
	}
}

// The saved file and its position are enough when another part is missing.
func TestStartPointWithAMissingPart(t *testing.T) {
	one, two := part(1, 1, 60, 7), part(2, 2, 120, 7)
	one.MissingSince = new(time.Now())
	row := &userstore.WatchProgress{PositionSeconds: 95, DurationSeconds: 180, LastFileID: new(2), FilePositionSeconds: new(35.0)}
	if got, ok, err := StartPoint([]*models.MediaFile{one, two}, two, row, 95); err != nil || !ok || got != (Point{2, 35}) {
		t.Fatalf("resolved %+v %t, %v, want 35 seconds into part two", got, ok, err)
	}
}

// A scan can leave one part, or one file can replace them all.
func TestLoneStart(t *testing.T) {
	first, second, whole := part(1, 1, 60, 7), part(2, 2, 120, 7), part(3, 0, 180, 7)
	for _, file := range []*models.MediaFile{first, second, whole} {
		file.PresentationPartTotal = 0
	}
	inSecond := userstore.WatchProgress{PositionSeconds: 95, DurationSeconds: 180, LastFileID: new(2), FilePositionSeconds: new(35.0)}
	firstEnded := userstore.WatchProgress{PositionSeconds: 60, DurationSeconds: 180, LastFileID: new(1), FilePositionSeconds: new(60.0)}
	single := userstore.WatchProgress{PositionSeconds: 95, DurationSeconds: 120, LastFileID: new(2)}
	for _, tc := range []struct {
		name           string
		file           *models.MediaFile
		row            userstore.WatchProgress
		sent           *float64
		position, hold float64
	}{
		{name: "another part is left", file: first, row: inSecond, hold: 95},
		{name: "the saved part is left", file: second, row: inSecond, position: 35},
		{name: "one file replaced them", file: whole, row: inSecond, position: 95},
		{name: "the part that is left had ended", file: first, row: firstEnded, hold: 60},
		{name: "a client sends the saved position", file: second, row: inSecond, sent: new(95.0), position: 35},
		{name: "a client sends it a little early", file: second, row: inSecond, sent: new(88.0), position: 28},
		{name: "a client sends it for another part", file: first, row: inSecond, sent: new(95.0), hold: 95},
		{name: "a client seeks", file: second, row: inSecond, sent: new(20.0), position: 20},
		{name: "a title that never had parts", file: second, row: single, position: 95},
		{name: "and a client sends its position", file: second, row: single, sent: new(95.0), position: 95},
	} {
		if position, hold := LoneStart(tc.file, tc.row, tc.sent); position != tc.position || hold != tc.hold {
			t.Errorf("%s: starts at %v holding %v, want %v holding %v", tc.name, position, hold, tc.position, tc.hold)
		}
	}
}

// A fallback can play a longer copy from another library. Naming the requested
// copy past its own end would resume the next part.
func TestSavedFileResumesWhereItStopped(t *testing.T) {
	requested, playing := part(1, 1, 600, 7), part(2, 1, 700, 8)
	files := []*models.MediaFile{requested, playing, part(3, 2, 600, 7)}
	for local, want := range map[float64]int{300: 1, 650: 2, 700: 1} {
		if got := SavedFile(files, requested, playing, local); got.ID != want {
			t.Errorf("at %v s saved file %d, want %d", local, got.ID, want)
		}
	}
}

func TestCopyReachesThePoint(t *testing.T) {
	one, two, short, elsewhere := part(1, 1, 120, 7), part(2, 2, 120, 7), part(3, 2, 30, 7), part(4, 2, 120, 8)
	director := part(6, 2, 120, 7)
	director.EditionKey = "directors-cut"
	files := []*models.MediaFile{one, two, short, elsewhere, director}
	only := func(ids ...int) func(*models.MediaFile) bool {
		return func(file *models.MediaFile) bool {
			for _, id := range ids {
				if file.ID == id {
					return true
				}
			}
			return false
		}
	}
	for _, tc := range []struct {
		name      string
		requested *models.MediaFile
		last      *int
		point     Point
		allowed   func(*models.MediaFile) bool
		want      int
	}{
		{name: "requested copy", requested: two, last: new(4), point: Point{2, 35}, allowed: everyone, want: 2},
		{name: "requested copy is too short", requested: short, point: Point{2, 35}, allowed: everyone, want: 2},
		{name: "last played copy", requested: one, last: new(4), point: Point{2, 35}, allowed: everyone, want: 4},
		{name: "same library first", requested: one, point: Point{2, 35}, allowed: everyone, want: 2},
		{name: "another library", requested: one, point: Point{2, 35}, allowed: only(3, 4, 6), want: 4},
		{name: "no copy reaches it", requested: one, point: Point{2, 35}, allowed: only(3, 6)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Copy(files, tc.requested, &userstore.WatchProgress{LastFileID: tc.last}, tc.point, tc.allowed)
			if tc.want == 0 {
				if !errors.Is(err, ErrUnplaced) {
					t.Fatalf("picked %+v, %v, want none", got, err)
				}
				return
			}
			if err != nil || got.ID != tc.want {
				t.Fatalf("picked %+v, %v, want file %d", got, err, tc.want)
			}
		})
	}
}
